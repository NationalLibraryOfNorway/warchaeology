// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v9/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v9/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v9/internal/testcheck"
	"github.com/spf13/afero"
)

func commandOutput(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, f)
	old := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = old }()
	err = executeCaptureCommand(t, args...)
	data, readErr := os.ReadFile(f.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	return data, err
}

func TestCompleteMalformedHTTP(t *testing.T) {
	const broken = "HTTP/1.1 broken\r\nX-Original: yes\r\n\r\nbody"
	const healthy = "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nnext"
	var input strings.Builder
	for i, block := range []string{broken, healthy} {
		fmt.Fprintf(&input, "WARC/1.1\r\nWARC-Type: response\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/%d\r\nContent-Type: application/http; msgtype=response\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", i, i, len(block), block)
	}
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, []byte(input.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := commandOutput(t, "cat", src); err != nil || string(data) != input.String() {
		t.Fatalf("cat changed raw records: %q, %v", data, err)
	}
	for _, flag := range []string{"--protocol-header", "--payload"} {
		if data, err := commandOutput(t, "cat", flag, src); err == nil || len(data) != 0 {
			t.Fatalf("cat %s: %q, %v", flag, data, err)
		}
	}
	for _, flag := range []string{"--response-code=200", "--mime-type=text/plain"} {
		if data, err := commandOutput(t, "ls", "--fields=a", flag, src); err != nil || strings.TrimSpace(string(data)) != "https://example.org/1" {
			t.Fatalf("ls %s: %q, %v", flag, data, err)
		}
	}
	indexPath := filepath.Join(t.TempDir(), "index.cdxj")
	if err := executeCaptureCommand(t, "index", "--index-file", indexPath, src); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(indexPath)
	rows := strings.Split(strings.TrimSpace(string(data)), "\n")
	if err != nil || len(rows) != 2 || !strings.Contains(rows[0], "https://example.org/0") || !strings.Contains(rows[1], `"status":"200"`) {
		t.Fatalf("index %s: %v", data, err)
	}
	for _, key := range []string{"status", "mime", "digest"} {
		if strings.Contains(rows[0], `"`+key+`":`) {
			t.Fatalf("unverified %s in %s", key, rows[0])
		}
	}
	if err := executeCaptureCommand(t, "validate", "--strict", src); err == nil {
		t.Fatal("strict validation missed malformed HTTP")
	}
	idx := t.TempDir()
	if err := executeCaptureCommand(t, "validate", "--keep-index", "--index-dir", idx, src); err != nil {
		t.Fatal(err)
	}
	checkpoints := openCommandCheckpoints(t, "validate", idx)
	stats, err := checkpoints.GetFileStats(src)
	if err != nil || stats == nil || stats.Records() != 2 || stats.ErrorCount() != 0 || stats.WarningCounts().Warnings != 1 || stats.WarningCounts().RawBlocks != 1 {
		t.Fatalf("validation did not finish with exactly one warning: %v, %v", stats, err)
	}
	for _, command := range []string{"repair", "convert warc"} {
		out := t.TempDir()
		args := append(strings.Fields(command), "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, src)
		err := executeCaptureCommand(t, args...)
		if (err != nil) != (command == "repair") {
			t.Fatalf("%s: %v", command, err)
		}
		data, err := os.ReadFile(filepath.Join(out, "input.warc"))
		if err != nil || !bytes.Contains(data, []byte(broken+"\r\n\r\n")) || !bytes.Contains(data, []byte(healthy+"\r\n\r\n")) {
			t.Fatalf("%s changed block bytes: %q, %v", command, data, err)
		}
	}
}

func TestDedupRejectsLossBeforePublication(t *testing.T) {
	for _, identity := range []bool{false, true} {
		for _, gap := range []bool{false, true} {
			t.Run(fmt.Sprintf("identity=%t/gap=%t", identity, gap), func(t *testing.T) {
				src := filepath.Join(t.TempDir(), "input.warc")
				out, work := t.TempDir(), t.TempDir()
				input := resourceBytes(1)
				start := len(input)
				if gap {
					input = append(append(input, "junk"...), resourceBytes(2)...)
				} else {
					input = append(input, "WARC"...)
				}
				if err := os.WriteFile(src, input, 0600); err != nil {
					t.Fatal(err)
				}
				err := executeCaptureCommand(t, "dedup", "--force", fmt.Sprintf("--one-to-one=%t", identity), "--output-dir", out, "--keep-index", "--index-dir", work, src)
				if gap {
					if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("[%d, %d)", start, start+4)) {
						t.Fatalf("gap: %v", err)
					}
				} else if tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err); !ok || !tail.Final {
					t.Fatalf("tail: %v", err)
				}
				if entries, err := os.ReadDir(out); err != nil || len(entries) != 0 {
					t.Fatalf("output after loss: %v, %v", entries, err)
				}
				key, err := filewalker.SourceLocator(afero.NewOsFs(), src)
				if err != nil {
					t.Fatal(err)
				}
				if cached, err := openCommandCheckpoints(t, "dedup", work).GetFileStats(key); err != nil || cached != nil {
					t.Fatalf("cached after loss: %v, %v", cached, err)
				}
			})
		}
	}
}

func TestUnboundedLookupRejectsOffsetInPadding(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, append([]byte("\r\n"), resourceBytes(1)...), 0600); err != nil {
		t.Fatal(err)
	}
	l := loader.FileStorageLoader{}
	if rec, err := l.RecordByStorageRef(t.Context(), "warcfile:"+src+"#0"); err == nil {
		testcheck.Close(t, rec)
		t.Fatal("returned a later record")
	}
	rec, err := l.RecordByStorageRef(t.Context(), "warcfile:"+src+"#2")
	if err != nil {
		t.Fatal(err)
	}
	testcheck.Close(t, rec)
}

func TestValidationIncompleteScanRetainsCause(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, append(resourceBytes(1), "WARC"...), 0600); err != nil {
		t.Fatal(err)
	}
	err := executeCaptureCommand(t, "validate", "--continue-on-error", src)
	if tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err); !ok || !tail.Final || tail.Stage != gowarc.WARCSignature {
		t.Fatalf("missing terminal scan failure: %v", err)
	}
}

func TestRetainedOutputRejectsDifferentReadPolicy(t *testing.T) {
	for _, name := range []string{"dedup", "convert warc"} {
		t.Run(name, func(t *testing.T) {
			args := append(strings.Fields(name), "--keep-index", "--index-dir", t.TempDir(), "--one-to-one", "--output-dir", t.TempDir(), "../testdata/warc/single-record.warc")
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, append(args, "--strict")...); err == nil || !strings.Contains(err.Error(), "incompatible read settings") {
				t.Fatalf("strict retry: %v", err)
			}
		})
	}
}

func TestIndexSkipsUnusableMetadata(t *testing.T) {
	src := filepath.Join(t.TempDir(), "captures.warc")
	bad := bytes.Replace(resourceBytes(2), []byte("2022-01-01T00:00:00Z"), []byte("invalid"), 1)
	input := bytes.Join([][]byte{resourceBytes(1), bad, resourceBytes(3)}, nil)
	if err := os.WriteFile(src, input, 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--strict=false", "--lenient", "--strict"} {
		dst := filepath.Join(t.TempDir(), "index.cdxj")
		err := executeCaptureCommand(t, "index", mode, "--index-file", dst, src)
		if mode == "--strict" {
			if err == nil {
				t.Fatal("strict indexing accepted invalid date")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		rows, err := os.ReadFile(dst)
		if err != nil || bytes.Count(rows, []byte("\n")) != 2 || !bytes.Contains(rows, []byte("https://example.org/1")) || !bytes.Contains(rows, []byte("https://example.org/3")) {
			t.Fatalf("%s: %s %v", mode, rows, err)
		}
	}
}

func TestIndexSkipsUnusableTargetURI(t *testing.T) {
	src := filepath.Join(t.TempDir(), "captures.warc")
	withoutTarget := func(id int, replacement string) []byte {
		return bytes.Replace(resourceBytes(id), fmt.Appendf(nil, "WARC-Target-URI: https://example.org/%d\r\n", id), []byte(replacement), 1)
	}
	metadata := bytes.Replace(withoutTarget(4, ""), []byte("WARC-Type: resource"), []byte("WARC-Type: metadata"), 1)
	input := bytes.Join([][]byte{
		resourceBytes(1),
		withoutTarget(2, ""),
		withoutTarget(3, "WARC-Target-URI:   \r\n"),
		metadata,
		withoutTarget(6, "WARC-Target-URI: http://[bad\r\n"),
		withoutTarget(7, "WARC-Target-URI: https://example.org/7\r\nWARC-Target-URI: https://example.org/8\r\n"),
		resourceBytes(5),
	}, nil)
	if err := os.WriteFile(src, input, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"index"}, {"index", "--lenient"}, {"index", "--post-append"}} {
		dst := filepath.Join(t.TempDir(), "index.cdxj")
		if err := executeCaptureCommand(t, append(args, "--index-file", dst, src)...); err != nil {
			t.Fatal(err)
		}
		rows, err := os.ReadFile(dst)
		if err != nil || bytes.Count(rows, []byte("\n")) != 2 || !bytes.Contains(rows, []byte("https://example.org/1")) || !bytes.Contains(rows, []byte("https://example.org/5")) {
			t.Fatalf("%v: %s %v", args, rows, err)
		}
	}
}
