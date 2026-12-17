// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warcdigest"
	"github.com/spf13/afero"
)

const invalidRevisitDate = "invalid revisit target date"

// Entry describes one occurrence of a WARC record at a particular source and offset.
type Entry struct {
	Audit            *Evidence    `json:"audit,omitzero"`
	Capture          *cdx.Capture `json:"capture"`
	Fingerprint      string       `json:"fingerprint"`
	Profile          string       `json:"profile,omitempty"`
	Truncated        bool         `json:"truncated,omitzero"`
	Segmented        bool         `json:"segmented,omitzero"`
	HasTrailers      bool         `json:"hasTrailers,omitzero"`
	StoredBodyLength int64        `json:"payloadLength"`
	Context          []string     `json:"context,omitempty"`
	Issue            string       `json:"issue,omitempty"`
}

type sourceInfo struct {
	Container *sourceInfo `json:"container,omitempty"`
	Locator   string      `json:"locator"`
	Size      int64       `json:"size"`
	Modified  time.Time   `json:"modified"`
}

func HashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *Store) ScanFile(ctx context.Context, fs afero.Fs, path string, emit func(*Entry) error) (result stat.Result, err error) {
	result = stat.NewResult(path)
	source, err := filewalker.SourceLocator(fs, path)
	if err != nil {
		return result, err
	}
	container, err := sourceContainer(source)
	if err != nil {
		return result, err
	}
	file, err := fs.Open(path)
	if err != nil {
		return result, err
	}
	info, err := file.Stat()
	if err != nil {
		return result, errors.Join(err, file.Close())
	}
	reader, err := gowarc.NewReader(file, gowarc.ReaderConfig{}, gowarc.WithAddMissingRecordId(false), gowarc.WithFixDigest(false))
	if err != nil {
		return result, errors.Join(err, file.Close())
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	for rec, readErr := range reader.Records() {
		if readErr != nil {
			return result, errors.Join(warc.ReadError(readErr), rec.Close())
		}
		unparsed := s.measureEvidence && warc.UnparsedHTTP(rec.WarcRecord)
		e, recordErr := inventoryRecord(rec, source, path, unparsed)
		if recordErr == nil && s.measureEvidence {
			if unparsed {
				e.Audit = &Evidence{Issue: UnparsedHTTPHeaders, Declared: e.Capture.GetDig()}
			} else {
				e.Audit, recordErr = measureRecord(rec.WarcRecord)
			}
		}
		closeErr := rec.Close()
		if recordErr != nil || closeErr != nil {
			return result, errors.Join(recordErr, closeErr)
		}
		if err = s.saveEntry(ctx, e); err != nil {
			return result, err
		}
		if err = emit(e); err != nil {
			return result, err
		}
		result.IncrRecords()
	}
	if result.Records() == 0 {
		return result, errors.New("incomplete archive: no WARC records")
	}
	after, err := file.Stat()
	if err != nil {
		return result, err
	}
	if info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return result, errors.New("source changed during inventory")
	}
	if err = s.Put("x/source/"+HashString(source), sourceInfo{Locator: source, Size: info.Size(), Modified: info.ModTime(), Container: container}); err != nil {
		return result, err
	}
	return result, ctx.Err()
}

func inventoryRecord(rec gowarc.Record, source, path string, unparsed bool) (*Entry, error) {
	wr := rec.WarcRecord
	if err := wr.Block().Cache(); err != nil {
		return nil, err
	}
	capture := cdx.NewCapture
	if unparsed {
		capture = cdx.CaptureFromWARCHeaders
	}
	c, err := capture(rec, source, filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("%s at %d: invalid capture metadata: %w", source, rec.Offset, err)
	}
	// These captures are private inventory lookup keys. Leave the WARC
	// and the public capture index untouched.
	if wr.Version() == gowarc.V1_0 {
		c.Uri = referenceURI(wr.Version(), c.Uri)
		c.Rou = referenceURI(wr.Version(), c.Rou)
		c.Ssu = cdx.CanonicalKey(c.Uri)
	}
	e := &Entry{Capture: c, Profile: wr.WarcHeader().Get(gowarc.WarcProfile), StoredBodyLength: warc.StoredBodyLength(wr)}
	e.Truncated = wr.Type() != gowarc.Revisit && wr.WarcHeader().Has(gowarc.WarcTruncated)
	for _, h := range *wr.WarcHeader() {
		if strings.HasPrefix(strings.ToLower(h.Name), "warc-segment-") {
			e.Segmented = true
		}
	}
	e.Segmented = e.Segmented || wr.Type() == gowarc.Continuation
	for _, name := range []string{gowarc.WarcConcurrentTo, gowarc.WarcWarcinfoID} {
		for _, value := range wr.WarcHeader().GetAll(name) {
			e.Context = append(e.Context, strings.Trim(value, "<>"))
		}
	}
	if length, err := wr.ContentLength(); err != nil || length != wr.Block().Size() {
		e.Issue = "invalid content length"
	}
	if wr.Type() == gowarc.Revisit && wr.WarcHeader().Get(gowarc.WarcRefersToDate) != "" && c.GetRod() == nil {
		e.Issue = invalidRevisitDate
	}
	if wr.RecordId() == "" {
		e.Issue = "missing record ID"
	}
	if b, ok := wr.Block().(gowarc.HttpBlock); ok {
		e.HasTrailers = b.HasTrailers()
	}
	e.Fingerprint, err = warcdigest.RecordFingerprint(wr)
	return e, err
}

func (s *Store) CheckSources(ctx context.Context) error {
	return s.VisitPrefix("x/source/", func(data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var source sourceInfo
		if err := json.Unmarshal(data, &source); err != nil {
			return err
		}
		if err := source.checkContainer(); err != nil {
			return err
		}
		f, err := filewalker.OpenSource(ctx, source.Locator)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if !source.matches(info) {
			return fmt.Errorf("source changed: %s", source.Locator)
		}
		return nil
	})
}

func (s sourceInfo) matches(info os.FileInfo) bool {
	return info.Size() == s.Size && info.ModTime().Equal(s.Modified)
}

func (s sourceInfo) checkContainer() error {
	if s.Container == nil {
		return nil
	}
	info, err := os.Stat(s.Container.Locator)
	if err != nil {
		return err
	}
	if !s.Container.matches(info) {
		return fmt.Errorf("source container changed: %s", s.Container.Locator)
	}
	return nil
}

func sourceContainer(locator string) (*sourceInfo, error) {
	path, err := filewalker.LocalContainer(locator)
	if err != nil || path == "" {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return &sourceInfo{Locator: path, Size: info.Size(), Modified: info.ModTime()}, nil
}

func (s *Store) CheckSource(locator string, info os.FileInfo) error {
	var source sourceInfo
	err := s.Get("x/source/"+HashString(locator), &source)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return fmt.Errorf("added source: %s", locator)
	}
	if err != nil {
		return err
	}
	if source.Locator != locator || !source.matches(info) {
		return fmt.Errorf("source changed: %s", locator)
	}
	return source.checkContainer()
}
