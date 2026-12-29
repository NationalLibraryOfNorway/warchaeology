// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestConvertWarcVersions(t *testing.T) {
	v10 := bytes.Replace(resourceBytes(1), []byte("WARC/1.1"), []byte("WARC/1.0"), 1)
	v11 := resourceBytes(2)
	src := filepath.Join(t.TempDir(), "mixed.warc")
	if err := os.WriteFile(src, bytes.Join([][]byte{v10, v11}, nil), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"default", nil, "1.0,1.1"},
		{"preserve", []string{"--warc-version=preserve"}, "1.0,1.1"},
		{"force-1.0", []string{"--warc-version=1.0"}, "1.0,1.0"},
		{"force-1.1", []string{"--warc-version=1.1"}, "1.1,1.1"},
		{"legacy-repair", []string{"--repair"}, "1.0,1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			args := []string{"convert", "warc", "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, src}
			if err := executeCaptureCommand(t, append(args, tc.flags...)...); err != nil {
				t.Fatal(err)
			}
			checkConvertedVersions(t, filepath.Join(out, "mixed.warc"), tc.want)
		})
	}
}

func TestConvertWarcCheckpointVersion(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	versions := []string{"preserve", "1.0", "1.1"}
	for _, initial := range versions {
		t.Run(initial, func(t *testing.T) {
			out := t.TempDir()
			args := []string{"convert", "warc", "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, "--keep-index", "--index-dir", t.TempDir(), src}
			if err := executeCaptureCommand(t, append(args, "--warc-version="+initial)...); err != nil {
				t.Fatal(err)
			}
			for _, requested := range versions {
				err := executeCaptureCommand(t, append(args, "--warc-version="+requested)...)
				if requested == initial {
					if err != nil {
						t.Errorf("same version rejected: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "incompatible read settings") {
					t.Errorf("switch to %s: expected incompatible checkpoint, got %v", requested, err)
				}
			}
			want := initial
			if initial == "preserve" {
				if err := executeCaptureCommand(t, args...); err != nil {
					t.Errorf("default should reuse preserve checkpoint: %v", err)
				}
				want = "1.1"
			}
			checkConvertedVersions(t, filepath.Join(out, "input.warc"), want)
		})
	}
}

func TestConvertWarcPreserveSalvagedVersion(t *testing.T) {
	src := filepath.Join(t.TempDir(), "short.warc")
	last := bytes.Replace(resourceWithBody(2, "abcdef"), []byte("WARC/1.1"), []byte("WARC/1.0"), 1)
	if err := os.WriteFile(src, append(resourceBytes(1), last[:len(last)-7]...), 0600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	err := executeCaptureCommand(t, "convert", "warc", "--incomplete-tail=salvage", "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, src)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "short.warc"))
	if err != nil || !bytes.Contains(data, []byte("WARC/1.0\r\n")) || !bytes.HasSuffix(data, []byte("abc\r\n\r\n")) {
		t.Fatalf("expected salvaged 1.0 record: %v", err)
	}
}

func checkConvertedVersions(t *testing.T, file, want string) {
	t.Helper()
	reader, err := gowarc.Open(file, gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	var versions []string
	for rec, err := range reader.Records() {
		if err != nil {
			t.Fatal(err)
		}
		versions = append(versions, strings.TrimPrefix(rec.WarcRecord.Version().String(), "WARC/"))
		testcheck.Close(t, rec)
	}
	if got := strings.Join(versions, ","); got != want {
		t.Fatalf("versions = %q, want %q", got, want)
	}
}

func TestConvertWarcPreserveDrop(t *testing.T) {
	first := bytes.Replace(resourceBytes(1), []byte("WARC/1.1"), []byte("WARC/1.0"), 1)
	data := bytes.Join([][]byte{
		tailMember(t, first),
		tailMember(t, resourceBytes(2)),
		corruptDeflate(t, resourceWithBody(3, "abcdef")),
	}, nil)
	src := filepath.Join(t.TempDir(), "capture.warc.gz")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	err := executeCaptureCommand(t, "convert", "warc", "--one-to-one", "--warc-version=preserve", "--incomplete-tail=drop", "--min-disk-free=0", "--output-dir", out, src)
	if err != nil {
		t.Fatal(err)
	}
	checkConvertedVersions(t, filepath.Join(out, "capture.warc.gz"), "1.0,1.1")
}
