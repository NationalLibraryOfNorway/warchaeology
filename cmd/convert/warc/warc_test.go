// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
)

var (
	testDataDir = filepath.Join("..", "..", "..", "testdata")
)

var testFiles = map[string]string{
	"empty":              filepath.Join(testDataDir, "warc", "empty.warc"),
	"single-record":      filepath.Join(testDataDir, "warc", "single-record.warc"),
	"samsung-with-error": filepath.Join(testDataDir, "warc", "samsung-with-error", "rec-33318048d933-20240317162652059-0.warc.gz"),
}

func TestConvertWarcFile(t *testing.T) {
	tests := []struct {
		name      string
		wantError bool
	}{
		{
			name: testFiles["empty"],
		},
		{
			name: testFiles["single-record"],
		},
		{
			name:      testFiles["samsung-with-error"],
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filename, err := filepath.Abs(tt.name)
			if err != nil {
				t.Fatalf("failed to get absolute path: %v", err)
			}

			warcWriterConfig, err := warcwriterconfig.New("test",
				warcwriterconfig.WithBufferTmpDir(t.TempDir()),
				warcwriterconfig.WithOutDir(t.TempDir()),
				warcwriterconfig.WithCompress(false),
			)
			if err != nil {
				t.Fatalf("failed to create warc writer config: %v", err)
			}

			o := &ConvertWarcOptions{
				WarcWriterConfig: warcWriterConfig,
			}
			defer testcheck.Close(t, o)

			result, err := (conversion.RunOptions{Writer: o.WarcWriterConfig}).ConvertFile(t.Context(), afero.NewOsFs(), filename, o.handleFile)
			if err != nil {
				if !tt.wantError {
					t.Fatal(err)
				}
			}
			if result.ErrorCount() > 0 {
				for _, err := range result.Errors() {
					t.Error(err)
				}
			}
		})
	}
}

// readFailureBlock injects a read failure while the converter is copying a cached record.
type readFailureBlock struct {
	gowarc.Block
	r io.Reader
}

func (b readFailureBlock) RawBytes() (io.Reader, error) { return b.r, nil }

type recordWithBlock struct {
	gowarc.WarcRecord
	block gowarc.Block
}

func (r recordWithBlock) Block() gowarc.Block { return r.block }

func TestFailedBuilderCopyAndRetry(t *testing.T) {
	input, err := filepath.Abs(testFiles["single-record"])
	if err != nil {
		t.Fatal(err)
	}
	tmp, out := t.TempDir(), t.TempDir()
	index, err := index.NewFileIndex(t.TempDir(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, index)
	writer, err := warcwriterconfig.New("test", warcwriterconfig.WithOutDir(out), warcwriterconfig.WithOneToOneWriter(true), warcwriterconfig.WithCompress(false))
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, writer)
	opts := &ConvertWarcOptions{WarcWriterConfig: writer, BuilderOptions: []gowarc.WarcRecordOption{gowarc.WithBufferTmpDir(tmp), gowarc.WithBufferMaxMemBytes(16)}}
	run := func(handler conversion.FileHandler) error {
		walker := filewalker.New(filewalker.WithFs(afero.NewOsFs()))
		defer testcheck.Close(t, walker)
		return (conversion.RunOptions{Writer: writer, Walker: walker, Index: index, Publication: conversion.PublishWithRecordErrors, Continue: true, Concurrency: 1}).Run(t.Context(), []string{input}, handler)
	}
	var attempted stat.Result
	err = run(func(ctx context.Context, fs afero.Fs, path string, get conversion.GetWriter) (stat.Result, error) {
		r, err := gowarc.Open(path, gowarc.ReaderConfig{})
		if err != nil {
			return nil, err
		}
		defer testcheck.Close(t, r)
		rec, err := r.Next()
		if err != nil {
			return nil, err
		}
		w, err := get(path, time.Now())
		if err != nil {
			return nil, errors.Join(err, rec.Close())
		}
		data := io.MultiReader(strings.NewReader(strings.Repeat("x", 4096)), iotest.ErrReader(syscall.ENOSPC))
		rec.WarcRecord = recordWithBlock{rec.WarcRecord, readFailureBlock{rec.WarcRecord.Block(), data}}
		attempted = stat.NewResult(path)
		return attempted, opts.handleRecord(w, rec, attempted, false)
	})
	if !errors.Is(err, syscall.ENOSPC) || attempted == nil || attempted.Records() != 0 {
		t.Fatalf("result=%v error=%v", attempted, err)
	}
	for _, dir := range []string{tmp, out} {
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 0 {
			t.Fatalf("after failure %s contains %v, error %v", dir, files, err)
		}
	}
	cached, err := index.GetFileStats(input)
	if err != nil || cached != nil {
		t.Fatalf("failed input checkpoint=%v error=%v", cached, err)
	}
	if err := run(opts.handleFile); err != nil {
		t.Fatal(err)
	}
	cached, err = index.GetFileStats(input)
	if err != nil || cached == nil || cached.Records() != 1 {
		t.Fatalf("retry checkpoint=%v error=%v", cached, err)
	}
	r, err := gowarc.Open(filepath.Join(out, filepath.Base(input)), gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, r)
	var ids []string
	for rec, err := range r.Records() {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.WarcRecord.WarcHeader().Get(gowarc.WarcRecordID))
		testcheck.Close(t, rec)
	}
	if len(ids) != 1 || ids[0] != "<urn:uuid:d7ae5c10-e6b3-4d27-967d-34780c58ba39>" {
		t.Fatalf("retry produced %v", ids)
	}
}
