// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"iter"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filter"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestFilterLimitAndNth(t *testing.T) {
	seq := recordsSeq(t,
		newTestRecord(t, gowarc.Response, "https://example.org/1", "text/html"),
		newTestRecord(t, gowarc.Resource, "https://example.org/2", "image/png"),
		newTestRecord(t, gowarc.Response, "https://example.org/3", "text/plain"),
	)

	filtered := Filter(seq, ByRecordType(gowarc.Response))
	limited := Limit(filtered, 1)

	count := 0
	for rec, err := range limited {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		count++
		if rec.WarcRecord.Type() != gowarc.Response {
			t.Fatalf("expected response record, got %v", rec.WarcRecord.Type())
		}
		_ = rec.Close()
	}

	if count != 1 {
		t.Fatalf("expected 1 record, got %d", count)
	}

	nth := Nth(seq, 2)
	count = 0
	for rec, err := range nth {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		count++
		if got := rec.WarcRecord.WarcHeader().Get(gowarc.WarcTargetURI); got != "https://example.org/2" {
			t.Fatalf("expected second record URI, got %s", got)
		}
		_ = rec.Close()
	}
	if count != 1 {
		t.Fatalf("expected nth to return 1 record, got %d", count)
	}
}

func TestComposePreservesNthOverLimit(t *testing.T) {
	seq := recordsSeq(t,
		newTestRecord(t, gowarc.Response, "https://example.org/1", "text/html"),
		newTestRecord(t, gowarc.Response, "https://example.org/2", "text/html"),
		newTestRecord(t, gowarc.Response, "https://example.org/3", "text/html"),
	)

	recordFilter := filter.New(filter.WithRecordTypes(gowarc.Response))
	composed := Compose(seq, recordFilter, 2, 1)

	count := 0
	for rec, err := range composed {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		count++
		if got := rec.WarcRecord.WarcHeader().Get(gowarc.WarcTargetURI); got != "https://example.org/2" {
			t.Fatalf("expected URI https://example.org/2, got %s", got)
		}
		_ = rec.Close()
	}

	if count != 1 {
		t.Fatalf("expected 1 record, got %d", count)
	}
}

func TestFilterPassesThroughError(t *testing.T) {
	testErr := errors.New("boom")
	seq := func(yield func(gowarc.Record, error) bool) {
		rec := gowarc.Record{WarcRecord: newTestRecord(t, gowarc.Response, "https://example.org/1", "text/html")}
		if !yield(rec, nil) {
			return
		}
		yield(gowarc.Record{}, testErr)
	}

	count := 0
	filtered := Filter(seq, ByRecordType(gowarc.Response))
	for rec, err := range filtered {
		if err != nil {
			if !errors.Is(err, testErr) {
				t.Fatalf("expected %v, got %v", testErr, err)
			}
			break
		}
		count++
		_ = rec.Close()
	}

	if count != 1 {
		t.Fatalf("expected 1 record before error, got %d", count)
	}
}

func recordsSeq(t *testing.T, records ...gowarc.WarcRecord) iter.Seq2[gowarc.Record, error] {
	t.Helper()
	return func(yield func(gowarc.Record, error) bool) {
		for _, record := range records {
			if !yield(gowarc.Record{WarcRecord: record}, nil) {
				return
			}
		}
	}
}

func newTestRecord(t *testing.T, recordType gowarc.RecordType, targetURI string, contentType string) gowarc.WarcRecord {
	t.Helper()

	rb := gowarc.NewRecordBuilder(recordType)
	rb.AddWarcHeader(gowarc.WarcTargetURI, targetURI)
	rb.AddWarcHeader(gowarc.ContentType, contentType)
	rb.AddWarcHeaderTime(gowarc.WarcDate, time.Now().UTC())
	rb.AddWarcHeaderInt64(gowarc.ContentLength, 0)

	rec, _, err := rb.Build()
	if err != nil {
		t.Fatalf("failed to build record: %v", err)
	}

	return rec
}

func TestRecoveryBeforeFiltering(t *testing.T) {
	const record = "WARC/1.1\r\nWARC-Type: response\r\nWARC-Record-ID: <urn:example:1>\r\n" +
		"WARC-Date: 2025-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\n" +
		"Content-Type: application/http; msgtype=response\r\nContent-Length: 3\r\n\r\nbad\r\n\r\n"
	reader, err := NewReader(iotest.OneByteReader(strings.NewReader("\r\njunk"+record)), 42, true, false,
		gowarc.WithNoValidation(), gowarc.WithRawBlockFallback())
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	var findings []error
	seq := Records(t.Context(), reader, func(err error) { findings = append(findings, err) })
	for rec, err := range Filter(seq, ByRecordType(gowarc.Resource)) {
		t.Fatalf("unexpected record at %d: %v", rec.Offset, err)
	}
	if len(findings) != 2 {
		t.Fatalf("findings = %v", findings)
	}
	if gap, ok := errors.AsType[*gowarc.SkippedBytesError](findings[0]); !ok || gap.Count != 4 || !strings.Contains(findings[0].Error(), "[44, 48)") {
		t.Fatalf("wrong physical gap: %v", findings[0])
	}
	if _, ok := errors.AsType[*gowarc.RawBlockFallbackError](findings[1]); !ok {
		t.Fatalf("missing raw fallback: %v", findings[1])
	}
}

func TestForceStopsAtIncompleteBlock(t *testing.T) {
	const input = "WARC/1.1\r\nWARC-Type: resource\r\nWARC-Record-ID: <urn:example:1>\r\n" +
		"WARC-Date: 2025-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\n" +
		"Content-Length: 10\r\n\r\nshort"
	dir := t.TempDir()
	reader, err := NewReader(strings.NewReader(input), 0, true, false,
		gowarc.WithPartialRecords(), gowarc.WithBufferTmpDir(dir), gowarc.WithBufferMaxMemBytes(1))
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	count := 0
	for rec, err := range Records(t.Context(), reader, LogRecovery("partial")) {
		count++
		tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err)
		if !ok || !tail.Final || tail.Expected != 10 || tail.Actual != 5 || rec.WarcRecord != nil {
			t.Fatalf("unexpected partial record: %+v, %v", rec, err)
		}
	}
	if files, err := os.ReadDir(dir); count != 1 || err != nil || len(files) != 0 {
		t.Fatalf("terminal errors=%d, remaining buffers=%v, err=%v", count, files, err)
	}
}

func TestForcePreservesReadAndCancellationErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("read failed")
	reader, err := NewReader(readerFunc(func([]byte) (int, error) {
		cancel()
		return 0, failure
	}), 0, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	var got error
	for _, err := range Records(ctx, reader, LogRecovery("failed")) {
		got = err
	}
	if !errors.Is(got, failure) || !errors.Is(got, context.Canceled) {
		t.Fatalf("lost read failure or cancellation: %v", got)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type countedSource struct {
	*bytes.Reader
	closes int
}

func (s *countedSource) Close() error { s.closes++; return nil }

func TestScanReaderOwnership(t *testing.T) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{nil, buf.Bytes(), {0x1f, 0x8b}} {
		src := &countedSource{Reader: bytes.NewReader(data)}
		reader, err := NewReader(src, 0, false, true)
		if len(data) == 2 {
			if err == nil || src.closes != 0 {
				t.Fatalf("failed construction: %v, closes=%d", err, src.closes)
			}
			testcheck.Close(t, src)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		seen := false
		for _, err := range ProcessRecords(ctx, reader.Records(), nil, nil) {
			seen = errors.Is(err, context.Canceled)
		}
		testcheck.Close(t, reader)
		if !seen || src.closes != 1 {
			t.Fatalf("cancellation=%v, closes=%d", seen, src.closes)
		}
	}
}

func TestRecordErrorPosition(t *testing.T) {
	cause := errors.New("invalid record")
	rec := gowarc.Record{Position: gowarc.Position{Offset: 42}, Validation: []error{cause}}
	for _, tc := range []struct {
		uncompressed bool
		key, message string
	}{
		{false, "offset", "offset 42: invalid record"},
		{true, "uncompressedOffset", "uncompressed offset 42: invalid record"},
	} {
		rec.Space = gowarc.Physical
		if tc.uncompressed {
			rec.Space = gowarc.Uncompressed
		}
		var finding error
		ReportValidation(rec, func(err error) { finding = err })
		e, ok := errors.AsType[RecordError](finding)
		if !ok || !errors.Is(e, cause) || e.Error() != tc.message || e.OffsetAttr().Key != tc.key || e.OffsetAttr().Value.Int64() != 42 {
			t.Fatalf("unexpected finding %v (%v)", finding, e.OffsetAttr())
		}
	}
}
