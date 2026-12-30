// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/workerpool"
)

// CheckReferences scans the collection once and writes a reference-only report.
func CheckReferences(ctx context.Context, root string, concurrency int, out io.Writer) (err error) {
	if concurrency < 1 {
		return errors.New("--concurrency must be at least 1")
	}
	dir, err := os.MkdirTemp("", "warc-audit-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	index, err := inventory.OpenReferenceIndex(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, index.Close()) }()
	a := referenceAudit{
		index: index, report: jsontext.NewEncoder(out),
		summary: Summary{Mode: "references", Complete: true, Counts: map[string]int{}},
	}
	if err := a.report.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := a.report.WriteToken(jsontext.String("records")); err != nil {
		return err
	}
	if err := a.report.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	slog.Info("Audit scanning WARC headers", "workers", concurrency)
	if err := a.scan(ctx, root, concurrency); err != nil {
		return err
	}
	if a.needsURI {
		slog.Info("Audit building exact URI and date lookup")
		if err := index.BuildURIIndex(ctx); err != nil {
			return err
		}
	}
	slog.Info("Audit resolving revisit references", "scratchFileBytes", index.FileBytes())
	if err := a.examine(ctx); err != nil {
		return err
	}
	if err := a.report.WriteToken(jsontext.EndArray); err != nil {
		return err
	}
	if err := a.report.WriteToken(jsontext.String("summary")); err != nil {
		return err
	}
	if err := json.MarshalEncode(a.report, a.summary); err != nil {
		return err
	}
	if err := a.report.WriteToken(jsontext.EndObject); err != nil {
		return err
	}
	if a.failed {
		return errors.New("collection audit has unresolved findings or incomplete coverage")
	}
	return nil
}

type referenceAudit struct {
	recovery bool
	index    *inventory.ReferenceIndex
	report   *jsontext.Encoder
	summary  Summary
	files    []*referenceFile
	emit     func(Finding) error
	needsURI bool
	failed   bool
}

func (a *referenceAudit) finding(f Finding) error {
	a.failed = true
	a.summary.Counts[f.Status]++
	if a.emit != nil {
		return a.emit(f)
	}
	return json.MarshalEncode(a.report, f)
}

type referenceFile struct {
	path     string
	relative string
	locator  string
	info     fs.FileInfo
}

type referenceScanResult struct {
	info     fs.FileInfo
	bytes    int64
	records  int64
	needsURI bool
}

func (a *referenceAudit) scan(ctx context.Context, root string, concurrency int) error {
	filesBefore := a.summary.Files
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool := workerpool.New(ctx, concurrency)
	var mu sync.Mutex
	var fatal error
	var total referenceScanResult
	nextLog := time.Now().Add(30 * time.Second)
	logProgress := func() {
		slog.Info("Audit header scan progress", "files", a.summary.Files, "inputBytes", total.bytes,
			"records", total.records, "scratchFileBytes", a.index.FileBytes())
	}
	recordFile := func(rel string, result referenceScanResult, fileErr, writeErr error, archive bool) error {
		mu.Lock()
		defer mu.Unlock()
		if fatal != nil {
			return fatal
		}
		if archive {
			a.summary.Files++
		}
		total.bytes += result.bytes
		total.records += result.records
		a.needsURI = a.needsURI || result.needsURI
		if time.Now().After(nextLog) {
			logProgress()
			nextLog = time.Now().Add(30 * time.Second)
		}
		if writeErr == nil && fileErr != nil {
			a.summary.Complete = false
			writeErr = a.finding(Finding{File: rel, Status: "unreadable", Detail: fileErr.Error()})
		}
		if writeErr != nil {
			fatal = writeErr
			cancel()
		}
		return writeErr
	}
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if walkErr != nil {
			return recordFile(rel, referenceScanResult{}, walkErr, nil, false)
		}
		if d.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(path); err != nil || info.IsDir() {
				return recordFile(rel, referenceScanResult{}, errors.New("directory or broken symlink excluded"), nil, false)
			}
		}
		if d.IsDir() || !IsWARCPath(path) {
			return nil
		}
		if !d.Type().IsRegular() {
			return recordFile(rel, referenceScanResult{}, errors.New("archive is not a regular file"), nil, true)
		}
		fileNumber := uint64(len(a.files))
		source := &referenceFile{path: path, relative: rel}
		a.files = append(a.files, source)
		return pool.Submit(func() {
			result, fileErr, writeErr := scanReferenceFile(ctx, a.index, path, fileNumber, a.recovery)
			source.info = result.info
			if diskspace.Exhausted(fileErr) {
				writeErr = fileErr
			}
			_ = recordFile(rel, result, fileErr, writeErr, true)
		})
	})
	if walkErr != nil {
		cancel()
	}
	pool.CloseWait()
	if fatal != nil {
		return fatal
	}
	if walkErr != nil {
		return walkErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	logProgress()
	if a.summary.Files == filesBefore {
		a.summary.Complete = false
		return a.finding(Finding{File: root, Status: "empty-input", Detail: "no WARC files found"})
	}
	return nil
}

func scanReferenceFile(ctx context.Context, index *inventory.ReferenceIndex, path string, fileNumber uint64, recovery bool) (result referenceScanResult, fileErr, writeErr error) {
	file, err := os.Open(path)
	if err != nil {
		return result, err, nil
	}
	info, err := file.Stat()
	if err != nil {
		return result, errors.Join(err, file.Close()), nil
	}
	reader, err := gowarc.NewReader(file, gowarc.ReaderConfig{}, gowarc.WithHeaderOnly(), gowarc.WithAddMissingRecordId(false))
	if err != nil {
		return result, errors.Join(err, file.Close()), nil
	}
	defer func() { fileErr = errors.Join(fileErr, reader.Close()) }()
	batch := index.Batch()
	defer batch.Cancel()
	defer func() {
		if writeErr == nil && ctx.Err() == nil {
			writeErr = batch.Flush()
		}
	}()
	for rec, err := range reader.Records() {
		if err != nil {
			return result, errors.Join(warc.ReadError(err), rec.Close()), nil
		}
		if err := ctx.Err(); err != nil {
			return result, errors.Join(err, rec.Close()), nil
		}
		if err := inventory.ReferenceFramingError(rec); err != nil {
			return result, errors.Join(err, rec.Close()), nil
		}
		row := inventory.ReferenceOccurrence{
			ReferenceRecord:   inventory.ReferenceHeaders(rec.WarcRecord),
			ReferenceLocation: inventory.ReferenceLocation{File: fileNumber, Offset: rec.Offset},
		}
		if recovery {
			row.Extent = rec.Size
			if row.PayloadType() {
				row.Digest = rec.WarcRecord.WarcHeader().Get(gowarc.WarcPayloadDigest)
			}
		}
		if err := rec.Close(); err != nil {
			return result, err, nil
		}
		if err := inventory.PutReference(batch, row); err != nil {
			return result, nil, err
		}
		result.records++
		result.bytes = rec.Offset + rec.Size
		result.needsURI = result.needsURI || row.NeedsURI()
	}
	if result.records == 0 {
		return result, errors.New("incomplete archive: no WARC records"), nil
	}
	after, err := file.Stat()
	if err == nil && (info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime())) {
		err = errors.New("source changed during inventory")
	}
	result.bytes = info.Size()
	result.info = info
	return result, err, nil
}

func (a *referenceAudit) examine(ctx context.Context) error {
	var first inventory.ReferenceOccurrence
	var reportedConflict bool
	return a.index.Visit(ctx, func(row inventory.ReferenceOccurrence) error {
		f := Finding{ID: row.ID, File: a.files[row.File].relative, Offset: row.Offset}
		// ID keys are adjacent. Report conflicting copies even when no revisit targets them.
		if first.ID != row.ID {
			first, reportedConflict = row, false
		} else if row.ID != "" && row.ReferenceRecord != first.ReferenceRecord && !reportedConflict {
			reportedConflict = true
			if err := a.finding(Finding{ID: row.ID, File: f.File, Offset: f.Offset, Status: "conflicting-id", Detail: "conflicting record ID"}); err != nil {
				return err
			}
		}
		if row.Type != gowarc.Revisit {
			if row.Issue == "" {
				return nil
			}
			f.Status, f.Detail = "invalid-record", row.Issue
			return a.finding(f)
		}
		a.summary.Revisits++
		status, target, detail, err := a.resolve(ctx, row)
		if err != nil {
			return err
		}
		if status == "reference-resolved" {
			a.summary.Counts[status]++
			return nil
		}
		if target != "" {
			added, err := a.index.MarkMissing(target)
			if err != nil {
				return err
			}
			if added {
				a.summary.Missing++
			}
		}
		f.Status, f.Target, f.Detail = status, target, detail
		return a.finding(f)
	})
}

func (a *referenceAudit) resolve(ctx context.Context, row inventory.ReferenceOccurrence) (status, target, detail string, err error) {
	_, err = a.index.Resolve(ctx, row)
	if err == nil {
		return "reference-resolved", "", "", nil
	}
	if missing, ok := errors.AsType[*inventory.MissingReference](err); ok {
		if missing.Depth == 1 {
			return "directly-dangling", missing.Identity, "", nil
		}
		return "transitively-dangling", missing.Identity, "", nil
	}
	if problem, ok := errors.AsType[inventory.ReferenceError](err); ok {
		return "unverifiable", "", problem.Error(), nil
	}
	return "", "", "", err
}
