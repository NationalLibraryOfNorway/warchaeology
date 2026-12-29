// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
)

type probeWriter struct {
	dir    string
	source gowarc.WarcRecord
	spill  int64
	files  int
}

func (w *probeWriter) Close() error { return nil }
func (w *probeWriter) Write(r gowarc.WarcRecord) (gowarc.WriteResult, error) {
	if w.source != nil && r != w.source {
		return gowarc.WriteResult{}, fmt.Errorf("unexpected block reconstruction")
	}
	if w.dir != "" {
		files, err := os.ReadDir(w.dir)
		if err != nil {
			return gowarc.WriteResult{}, err
		}
		w.files = len(files)
		for _, file := range files {
			size, err := spillSize(filepath.Join(w.dir, file.Name()))
			if err != nil {
				return gowarc.WriteResult{}, err
			}
			w.spill += size
		}
	}
	_, err := gowarc.WriteRecord(io.Discard, r)
	return gowarc.WriteResult{}, err
}

// Directory entries on Windows can report stale sizes while gowarc still
// has the spill open. Query a separate handle without moving the writer offset.
func spillSize(path string) (size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func TestSelectiveOpenSpillSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spill")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"", "payload"} {
		if _, err := f.WriteString(data); err != nil {
			t.Error(err)
			break
		}
		if size, err := spillSize(path); err != nil || size != int64(len(data)) {
			t.Errorf("open spill size=%d, want %d, err=%v", size, len(data), err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func repairFixture(mode string, size int) (string, flag.RepairSelection) {
	entity := strings.Repeat("x", size)
	body := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(entity), entity)
	block := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + body
	kind, media := "response", "application/http; msgtype=response"
	label := func(value string) string {
		return fmt.Sprintf("WARC-Payload-Digest: sha256:%x\r\n", sha256.Sum256([]byte(value)))
	}
	digest := label(body)
	only := flag.RepairSelection{gowarc.RepairLegacyChunkedDigest: true}
	switch mode {
	case "clean":
		digest = label(entity)
	case "incorrect":
		digest = label("incorrect")
		only = flag.RepairSelection{gowarc.RepairIncorrectDigests: true}
	case "missing":
		digest = ""
		only = flag.RepairSelection{gowarc.RepairMissingDigests: true}
	case "combined":
		only[gowarc.RepairMissingDigests] = true
		only[gowarc.RepairSyntax] = true
		only[gowarc.RepairWarcFields] = true
	case "fields":
		kind, media = "metadata", "application/warc-fields"
		block = "Foo: bar\n" + strings.Repeat("Bar: "+strings.Repeat("x", 1017)+"\r\n", size/1024)
		digest = fmt.Sprintf("WARC-Block-Digest: sha256:%x\r\n", sha256.Sum256([]byte(block)))
		only = flag.RepairSelection{gowarc.RepairWarcFields: true}
	}
	return fmt.Sprintf("WARC/1.1\r\nWARC-Type: %s\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-000000000001>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\nContent-Type: %s\r\n%sContent-Length: %d\r\n\r\n%s\r\n\r\n", kind, media, digest, len(block), block), only
}

func measureRepair(t testing.TB, o *ConvertWarcOptions, input, dir, mode string) probeWriter {
	reader, err := gowarc.NewReader(strings.NewReader(input), gowarc.ReaderConfig{}, o.WarcRecordOptions...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	rec, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	w := probeWriter{dir: dir}
	if mode != "fields" {
		w.source = rec.WarcRecord
	}
	result := stat.NewResult("synthetic")
	if err := o.handleRecord(&w, rec, result, false); err != nil {
		t.Fatal(err)
	}
	if result.ErrorCount() != 0 || (result.Repaired() == 1) != (mode != "clean") {
		t.Fatalf("%s: repaired=%d errors=%v", mode, result.Repaired(), result.Errors())
	}
	return w
}

func TestSelectiveDiskBacked(t *testing.T) {
	for _, mode := range []string{"clean", "legacy", "incorrect", "missing", "combined", "fields"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			input, only := repairFixture(mode, 4096)
			o := &ConvertWarcOptions{only: only, preserveVersion: true}
			o.configureRepair([]gowarc.WarcRecordOption{gowarc.WithRawBlockFallback(), gowarc.WithBufferMaxMemBytes(1), gowarc.WithBufferTmpDir(dir)})
			w := measureRepair(t, o, input, dir, mode)
			if mode != "fields" && (w.files != 1 || w.spill == 0) {
				t.Errorf("expected one spill, got %d files, %d bytes", w.files, w.spill)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("temporary files %v: %v", files, err)
			}
		})
	}
}

func BenchmarkSelectiveRepair(b *testing.B) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(old) })
	for _, size := range []int{4096, 2 << 20} {
		for _, mode := range []string{"clean", "legacy", "incorrect", "missing", "combined", "fields"} {
			b.Run(fmt.Sprintf("%s/%d", mode, size), func(b *testing.B) {
				dir := b.TempDir()
				input, only := repairFixture(mode, size)
				o := &ConvertWarcOptions{only: only, preserveVersion: true}
				o.configureRepair([]gowarc.WarcRecordOption{gowarc.WithRawBlockFallback(), gowarc.WithBufferTmpDir(dir)})
				w := measureRepair(b, o, input, dir, mode)
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				for b.Loop() {
					measureRepair(b, o, input, "", mode)
				}
				b.ReportMetric(float64(w.spill), "temp-B-at-write")
			})
		}
	}
}
