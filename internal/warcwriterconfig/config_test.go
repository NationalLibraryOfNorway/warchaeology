// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcwriterconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
)

func TestSyncFailureRollsBackPublication(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "2026")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, "staged")
	dest := filepath.Join(dir, "out.warc")
	if err := os.WriteFile(stage, []byte("output"), 0600); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("directory sync failed")
	err := publishStaged(stage, dest, root, func(path string) error {
		if path == root {
			return failure
		}
		return nil
	}, func() error { t.Fatal("output hook ran before durable publication"); return nil })
	if !errors.Is(err, failure) {
		t.Fatalf("publication returned %v", err)
	}
	if _, err = os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after failed sync: %v", err)
	}
}

func TestIdentityAppendPositions(t *testing.T) {
	for name, compressed := range map[string]bool{"plain": false, "gzip": true} {
		t.Run(name, func(t *testing.T) {
			cfg, err := New("redupe", WithOutDir(t.TempDir()), WithOneToOneWriter(true), WithCompress(compressed))
			if err != nil {
				t.Fatal(err)
			}
			set := cfg.NewIdentitySet(func(b gowarc.WarcRecordBuilder) error {
				_, err := b.WriteString("software: test\r\n")
				return err
			})
			defer func() {
				if err := set.Release(); err != nil {
					t.Error(err)
				}
			}()
			if err := set.Start(t.Context(), 1, "source.warc"); err != nil {
				t.Fatal(err)
			}
			var end int64
			for _, id := range []string{"initial", "deferred"} {
				wr := warctest.Resource(t, id, "text/plain", id)
				name, offset, err := set.Write(1, wr)
				if err != nil {
					t.Fatal(err)
				}
				if err := set.Release(); err != nil {
					t.Fatal(err)
				}
				if offset <= 0 || end != 0 && offset != end {
					t.Fatalf("offset %d after previous end %d", offset, end)
				}
				rd, err := gowarc.Open(filepath.Join(cfg.OutDir, name), gowarc.ReaderConfig{Offset: offset})
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, rd)
				rec, err := rd.Next()
				if err != nil {
					t.Fatal(err)
				}
				if rec.WarcRecord.RecordId() != wr.RecordId() || rec.Space != gowarc.Physical || rec.Offset != offset {
					t.Fatalf("unexpected record %s at %+v", rec.WarcRecord.RecordId(), rec.Position)
				}
				end = offset + rec.Size
				testcheck.Close(t, rec)
			}
			if err := set.Finish(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIdentityConstructorFailureCleansUp(t *testing.T) {
	cfg, err := New("convert", WithOutDir(t.TempDir()), WithOneToOneWriter(true))
	if err != nil {
		t.Fatal(err)
	}
	cfg.FileWriterOptions = append(cfg.FileWriterOptions, gowarc.WithCompressionLevel(10))
	if _, _, err := cfg.WriterForInput(t.Context(), "source.warc", time.Time{}); err == nil {
		t.Fatal("accepted invalid compression level")
	}
	entries, err := os.ReadDir(cfg.OutDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("output after constructor failure: %v, %v", entries, err)
	}
}
