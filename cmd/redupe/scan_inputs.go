// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/spf13/afero"
)

type sourceSnapshot struct {
	Path      string `json:"-"`
	Locator   string
	Version   filewalker.FileVersion
	Container *filewalker.FileVersion
	SHA256    string
}

func (s sourceSnapshot) checkContainer() error {
	version, exists, err := filewalker.ContainerVersion(s.Locator)
	if err != nil {
		return err
	}
	if exists != (s.Container != nil) || exists && !s.Container.Matches(version) {
		return fmt.Errorf("source container changed: %s", s.Locator)
	}
	return nil
}

func (s sourceSnapshot) checkFile(file afero.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !s.Version.Matches(filewalker.VersionOf(info)) {
		return fmt.Errorf("source changed: %s", s.Locator)
	}
	return s.checkContainer()
}

// Workers read, reconstruct and hash independently. The mutex serializes
// registration and output decisions, including the write and donor claim.
// No worker waits for a record that has not been seen.
type stream struct {
	// Writers and their close hooks outlive the file worker context.
	writerCtx context.Context
	*RedupeOptions
	mu                                sync.Mutex
	stages                            map[string]*periodOutput
	previewSources                    map[uint64]bool
	identityOwners                    map[string]uint64
	active                            []*periodOutput
	needsURI, hasContext, hasConflict bool
}

func (o *stream) scanInputs(ctx context.Context) error {
	o.writerCtx = ctx
	paths := slices.Clone(o.Paths)
	slices.Sort(paths)
	err := o.FileWalker.ProcessInputs(ctx, paths, o.Concurrency, false, func(ctx context.Context, fs afero.Fs, path string) error {
		locator, err := filewalker.SourceLocator(fs, path)
		if err != nil {
			return err
		}
		snapshot := sourceSnapshot{Locator: locator, Path: path}
		_, err = filewalker.PrePostHookContext(ctx, fs, path, o.OpenInputFileHook, o.CloseInputFileHook,
			func(fs afero.Fs, path string) (stat.Result, error) { return o.scanInput(ctx, fs, path, &snapshot) })
		if err != nil {
			return err
		}
		info, err := fs.Stat(path)
		if err != nil {
			return err
		}
		if !snapshot.Version.Matches(filewalker.VersionOf(info)) {
			return fmt.Errorf("source changed after inventory: %s", locator)
		}
		return snapshot.checkContainer()
	})
	if err != nil {
		return err
	}
	if o.needsURI {
		if err := o.inventory.BuildURIIndex(ctx); err != nil {
			return err
		}
	}
	return o.finishPending(ctx)
}

func (o *stream) scanInput(ctx context.Context, fs afero.Fs, path string, snapshot *sourceSnapshot) (result stat.Result, err error) {
	result = stat.NewResult(path)
	file, err := fs.Open(path)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return result, err
	}
	snapshot.Version = filewalker.VersionOf(info)
	container, exists, err := filewalker.ContainerVersion(snapshot.Locator)
	if err != nil {
		return result, err
	}
	if exists {
		snapshot.Container = &container
	}

	o.mu.Lock()
	number := uint64(len(o.sources))
	o.sources = append(o.sources, *snapshot)
	o.mu.Unlock()
	var options []gowarc.WarcRecordOption
	if o.Audit && !o.VerifyPayloads {
		options = append(options, gowarc.WithHeaderOnly())
	}
	hash := sha256.New()
	reader, err := gowarc.NewReader(io.TeeReader(file, hash), gowarc.ReaderConfig{}, options...)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()

	for rec, readErr := range reader.Records() {
		if readErr == nil {
			readErr = ctx.Err()
		}
		if readErr == nil {
			readErr = inventory.ReferenceFramingError(rec)
		}
		if readErr != nil {
			return result, errors.Join(warc.ReadError(readErr), rec.Close())
		}
		record := rec.WarcRecord
		row := inventory.ReferenceHeaders(record)
		var contextIDs []string
		for _, name := range []string{gowarc.WarcConcurrentTo, gowarc.WarcWarcinfoID} {
			for _, value := range record.WarcHeader().GetAll(name) {
				contextIDs = append(contextIDs, strings.Trim(value, "<>"))
			}
		}
		row.Context = strings.Join(contextIDs, "\x00")
		date, dateErr := record.Date()
		if dateErr != nil {
			return result, errors.Join(fmt.Errorf("invalid capture metadata at %d: %w", rec.Offset, dateErr), rec.Close())
		}
		row.Date = date.UTC().Format(time.RFC3339Nano)
		occurrence := inventory.ReferenceOccurrence{ReferenceRecord: row, ReferenceLocation: inventory.ReferenceLocation{File: number, Offset: rec.Offset}}
		if row.NeedsURI() && (!o.Audit || o.VerifyPayloads) {
			occurrence.Digest = record.WarcHeader().Get(gowarc.WarcPayloadDigest)
		}
		period := o.period(date)
		if period == "" {
			return result, errors.Join(fmt.Errorf("period start for %s falls outside years 0000-9999", row.Date), rec.Close())
		}
		err = o.process(ctx, period, occurrence, &rec)
		if err = errors.Join(err, rec.Close()); err != nil {
			return result, err
		}
		result.IncrRecords()
	}
	if result.Records() == 0 {
		return result, errors.New("incomplete archive: no WARC records")
	}
	if _, err := io.Copy(hash, file); err != nil {
		return result, err
	}
	if err := snapshot.checkFile(file); err != nil {
		return result, err
	}
	snapshot.SHA256 = hex.EncodeToString(hash.Sum(nil))
	o.mu.Lock()
	o.sources[number] = *snapshot
	o.mu.Unlock()
	return result, nil
}

func (o *RedupeOptions) fingerprint() (string, error) {
	sources := slices.Clone(o.sources)
	slices.SortFunc(sources, func(a, b sourceSnapshot) int { return strings.Compare(a.Locator, b.Locator) })
	value := struct {
		Settings RedupeConfiguration
		Sources  []sourceSnapshot
	}{o.report.Configuration, sources}
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	return inventory.HashString(string(data)), nil
}

func (o *RedupeOptions) checkSources(ctx context.Context, used map[uint64]bool) error {
	for number := range used {
		source := o.sources[number]
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := source.checkContainer(); err != nil {
			return err
		}
		file, err := filewalker.OpenSource(source.Locator)
		if err != nil {
			return err
		}
		if err := errors.Join(source.checkFile(file), file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (o *RedupeOptions) storageRef(row inventory.ReferenceOccurrence) string {
	return fmt.Sprintf("warcfile:%s#%d", o.sources[row.File].Locator, row.Offset)
}

func (source sourceSnapshot) load(ctx context.Context, row inventory.ReferenceOccurrence) (gowarc.WarcRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := source.checkContainer(); err != nil {
		return nil, err
	}
	file, err := filewalker.OpenSource(source.Locator)
	if err != nil {
		return nil, err
	}
	if err = source.checkFile(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	reader, err := gowarc.NewReader(file, gowarc.ReaderConfig{Offset: row.Offset})
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	rec, err := reader.Next()
	err = errors.Join(err, reader.Close())
	if err == nil && (rec.Offset != row.Offset || rec.WarcRecord.RecordId() != row.ID || rec.WarcRecord.Type() != row.Type) {
		err = errors.New("record changed since inventory")
	}
	if err != nil {
		return nil, errors.Join(err, rec.Close())
	}
	return rec.WarcRecord, nil
}
