// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdx

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const legacyRecord = "org,example)/ 20251102030405 https://example.org/ text/html 301 ABC https://example.org/next A 100 0 nested/a.warc.gz"
const legacyDonor = " 45 123 donor.warc.gz"

func TestLegacyProfiles(t *testing.T) {
	for _, tc := range []struct{ format, extra string }{{"cdx11", ""}, {"cdx14", legacyDonor}} {
		t.Run(tc.format, func(t *testing.T) {
			var decoder RowDecoder
			if tc.format == "cdx11" {
				c, err := decoder.Decode([]byte(strings.ReplaceAll(CDX11Legend, " ", "|")), false)
				if err != nil || c != nil {
					t.Fatal(c, err)
				}
			}
			row := legacyRecord + tc.extra
			encoded := strings.ReplaceAll(row, " ", string(decoder.Delimiter()))
			c, err := decoder.Decode([]byte(encoded), false)
			if err != nil {
				t.Fatal(err)
			}
			m, err := CDXJProperties(c)
			if err != nil {
				t.Fatal(err)
			}
			got, err := LegacyLine(c, m, tc.format)
			if err != nil || string(got) != row {
				t.Fatal(string(got), err)
			}
		})
	}
	var decoder RowDecoder
	for _, length := range []string{"0", "-"} {
		c, err := decoder.Decode([]byte(strings.Replace(legacyRecord, " 100 0 ", " "+length+" 0 ", 1)), true)
		if err != nil {
			t.Fatal(err)
		}
		m, err := CDXJProperties(c)
		if err != nil || m["length"] != length {
			t.Fatal(m, err)
		}
	}
}

type countingReader struct {
	io.ReaderAt
	n int
}

func (r *countingReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	r.n += n
	return n, err
}

func TestLowerBoundFindsFirstDuplicate(t *testing.T) {
	var data bytes.Buffer
	for i := 0; i < 12000; i++ {
		fmt.Fprintf(&data, "%06d %s\n", i/3, strings.Repeat("x", 50+i%89))
	}
	r := &countingReader{ReaderAt: bytes.NewReader(data.Bytes())}
	for _, key := range []string{"000000", "003998", "003999", "004000"} {
		r.n = 0
		pos, err := lowerBound(t.Context(), r, 0, int64(data.Len()), RowDecoder{}, key+" ")
		want := bytes.Index(data.Bytes(), []byte(key+" "))
		if want < 0 {
			want = data.Len()
		}
		if err != nil || int(pos) != want || r.n >= data.Len()/3 {
			t.Fatalf("key %s: offset %d, want %d; read %d/%d bytes: %v", key, pos, want, r.n, data.Len(), err)
		}
	}
}

func TestFlatQueries(t *testing.T) {
	row := func(key string) string { return strings.Replace(legacyRecord, "org,example)/", key, 1) }
	for _, suffix := range []string{".cdx", ".cdx.gz"} {
		t.Run(suffix, func(t *testing.T) {
			var data bytes.Buffer
			for _, part := range []string{CDX11Legend + "\r\n" + row("org,example)/") + "\n", row("org,example)/") + "\n" + row("org,example)/path") + "\n" + row("org,example,www)/")} {
				if suffix == ".cdx" {
					data.WriteString(part)
				} else {
					gz := gzip.NewWriter(&data)
					_, _ = io.WriteString(gz, part)
					if err := gz.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			path := filepath.Join(t.TempDir(), "index"+suffix)
			if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			idx, err := OpenFlat(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = idx.Close() })
			for _, tc := range []struct {
				match string
				want  int
			}{{"exact", 2}, {"prefix", 3}, {"domain", 4}} {
				t.Run(tc.match, func(t *testing.T) {
					t.Parallel()
					q, err := ParseQuery(map[string][]string{"url": {"https://example.org/"}, "matchType": {tc.match}})
					if err != nil {
						t.Fatal(err)
					}
					n := 0
					_, err = q.Run(t.Context(), idx, func(*Capture) error { n++; return nil })
					if err != nil || n != tc.want {
						t.Fatal(n, err)
					}
				})
			}
		})
	}
}
func TestFlatIndexReadFailures(t *testing.T) {
	for _, row := range []string{"bad", "key 20251102030405 {broken}"} {
		if err := WalkIndex(t.Context(), strings.NewReader(row), func(*Capture) error { return nil }); err == nil {
			t.Fatal("accepted malformed input")
		}
	}
	for _, query := range []string{"__wb_method=post&__wb_method=put", "__wb_method=patch"} {
		row := strings.Replace(legacyRecord, "org,example)/", "org,example)/?"+query, 1)
		err := WalkIndex(t.Context(), strings.NewReader(CDX11Legend+"\n"+row), func(*Capture) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "line 2: ambiguous legacy request method") {
			t.Errorf("query %q: got %v", query, err)
		}
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	_, _ = io.WriteString(gz, legacyRecord)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	err := ReadIndex("test.cdx.gz", bytes.NewReader(data.Bytes()[:data.Len()-4]), func(r io.Reader) error {
		return WalkIndex(context.Background(), r, func(*Capture) error { return nil })
	})
	if err == nil {
		t.Fatal("accepted truncated gzip")
	}
}

func TestFlatWideUnterminatedRow(t *testing.T) {
	key := "org,example)/" + strings.Repeat("z", 1<<20)
	row := strings.Replace(legacyRecord, "org,example)/", key, 1)
	path := filepath.Join(t.TempDir(), "wide.cdx")
	if err := os.WriteFile(path, []byte(legacyRecord+"\n"+row), 0600); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenFlat(path)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)
	found := false
	err = idx.Scan(t.Context(), key+" ", prefixEnd(key+" "), func(c *Capture) error { found = c.GetSsu() == key; return nil })
	if err != nil || !found {
		t.Fatal("wide row not found", err)
	}
}

func TestWalkIndexRetainsReplayFields(t *testing.T) {
	var input strings.Builder
	for i := range 100 {
		fmt.Fprintf(&input, "key 20250102030405 {\"url\":\"https://example.org/\",\"method\":\"POST\",\"requestBody\":\"q=1\",\"offset\":%d,\"length\":2,\"filename\":\"%d.warc\"}\n", i, i)
	}
	var captures []*Capture
	err := WalkIndex(t.Context(), strings.NewReader(input.String()), func(c *Capture) error {
		captures = append(captures, c)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range captures {
		fields, err := CDXJProperties(c)
		if err != nil {
			t.Fatal(err)
		}
		if fields["filename"] != c.GetFilename() || c.GetMethod() != "POST" || c.GetRequestBody() != "q=1" {
			t.Fatalf("incorrect retained fields for %s", c.GetFilename())
		}
	}
}

func TestUppercaseGzipExport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.cdx.GZ")
	out, err := NewOutput(nil, path, "cdx11", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, out)
	var decoder RowDecoder
	c, err := decoder.Decode([]byte(legacyRecord), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WriteCapture(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := out.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenFlat(path)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)
	var count int
	err = idx.Scan(t.Context(), "", "", func(*Capture) error { count++; return nil })
	if err != nil || count != 1 {
		t.Fatalf("read back %d captures: %v", count, err)
	}
}
