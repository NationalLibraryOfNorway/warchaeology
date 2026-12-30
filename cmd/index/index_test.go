// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filter"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/spf13/afero"
	"github.com/spf13/viper"
)

type fixture struct {
	Name string `json:"name"`
	Post bool   `json:"post"`
	Warc []byte `json:"warc"`
	Cdxj string `json:"cdxj"`
}

func fixtures(t *testing.T) []fixture {
	t.Helper()
	b, e := os.ReadFile("testdata/reference.json")
	if e != nil {
		t.Fatal(e)
	}
	var f []fixture
	if e = json.Unmarshal(b, &f); e != nil {
		t.Fatal(e)
	}
	return f
}

func options(sink cdx.Sink, paths ...string) *IndexOptions {
	return &IndexOptions{
		Paths:             paths,
		Concurrency:       2,
		FileWalker:        filewalker.New(filewalker.WithFs(afero.NewOsFs())),
		Filter:            filter.New(filter.WithRecordTypes(gowarc.Response | gowarc.Revisit | gowarc.Resource | gowarc.Metadata)),
		DefaultRecords:    true,
		Sink:              sink,
		WarcRecordOptions: []gowarc.WarcRecordOption{gowarc.WithSyntaxErrorPolicy(gowarc.ErrWarn), gowarc.WithSpecViolationPolicy(gowarc.ErrWarn)},
	}
}

func entries(t *testing.T, s string) []any {
	t.Helper()
	out := []any{}
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 {
			t.Fatalf("invalid line %q", line)
		}
		var m any
		if e := json.Unmarshal([]byte(fields[2]), &m); e != nil {
			t.Fatal(e)
		}
		out = append(out, []any{fields[0], fields[1], m})
	}
	return out
}

func TestConvertLegacyRequestWithProducerKey(t *testing.T) {
	const prefix = "example.com/search?__wb_method=post&q=cats 20250102030405 "
	const row = prefix + "https://example.com/search text/html 200 - - - 40 2 test.warc"
	const fields = `"url":"https://example.com/search","mime":"text/html","status":"200","length":"40","offset":"2","filename":"test.warc"`
	for _, tc := range []struct {
		format, legend, donorColumns, donorFields string
	}{
		{format: "cdx11", legend: cdx.CDX11Legend + "\n"},
		{format: "cdx14", donorColumns: " 77 8 donor.warc", donorFields: `,"orig.length":"77","orig.offset":"8","orig.filename":"donor.warc"`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input.cdx")
			if err := os.WriteFile(path, []byte(tc.legend+row+tc.donorColumns+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			sink, err := cdx.NewOutput(&out, "-", "cdxj", "", false)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, sink)
			o := options(sink, path)
			defer testcheck.Close(t, o)
			if err := o.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := prefix + "{" + fields + tc.donorFields + "}"
			if !reflect.DeepEqual(entries(t, out.String()), entries(t, want)) {
				t.Fatalf("got %s, want %s", out.String(), want)
			}

			db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: badgerFormat, Dir: t.TempDir(), IndexOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, db)
			imp := options(db, path)
			defer testcheck.Close(t, imp)
			if err := imp.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot reconstruct legacy request key") {
				t.Fatalf("Badger import error = %v", err)
			}
		})
	}
}

func TestPinnedCDXJ(t *testing.T) {
	for _, f := range fixtures(t) {
		name := f.Name
		if f.Post {
			name += "-post"
		}
		for _, lenient := range []bool{false, true} {
			caseName := name
			if lenient {
				caseName += "-lenient"
			}
			t.Run(caseName, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), f.Name)
				if e := os.WriteFile(path, f.Warc, 0600); e != nil {
					t.Fatal(e)
				}
				var out bytes.Buffer
				sink, e := cdx.NewOutput(&out, "-", "cdxj", "", false)
				if e != nil {
					t.Fatal(e)
				}
				defer testcheck.Close(t, sink)
				o := options(sink, path)
				if lenient {
					t.Cleanup(viper.Reset)
					viper.Set(flag.LenientValidation, true)
					o.WarcRecordOptions = (flag.WarcRecordOptionFlags{}).IndexRecordOptions()
				}
				o.PostAppend = f.Post
				defer testcheck.Close(t, o)
				if e = o.Run(context.Background()); e != nil {
					t.Fatal(e)
				}
				got, want := entries(t, out.String()), entries(t, f.Cdxj)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("got:\n%s\nwant:\n%s", out.String(), f.Cdxj)
				}
			})
		}
	}
}

func TestPinnedPostQueries(t *testing.T) {
	b, e := os.ReadFile("testdata/post.json")
	if e != nil {
		t.Fatal(e)
	}
	var cases []struct {
		Name   string `json:"name"`
		Mime   string `json:"mime"`
		Body   string `json:"body"`
		Length string `json:"length"`
		Query  string `json:"query"`
	}
	if e = json.Unmarshal(b, &cases); e != nil {
		t.Fatal(e)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			b, e := base64.StdEncoding.DecodeString(c.Body)
			if e != nil {
				t.Fatal(e)
			}
			got, e := cdx.RequestQuery(c.Mime, c.Length, bytes.NewReader(b))
			if e != nil {
				t.Fatal(e)
			}
			if got != c.Query {
				t.Fatalf("got %q want %q", got, c.Query)
			}
		})
	}
}

type failingSink struct {
	err   error
	flush bool
}

func (s failingSink) WriteCapture(context.Context, *cdx.Capture) error {
	if s.flush {
		return nil
	}
	return s.err
}

func (s failingSink) Flush(context.Context) error { return s.err }

func (s failingSink) Close() error { return nil }

func TestIngestionErrors(t *testing.T) {
	sentinel := errors.New("sink failure")
	for _, flush := range []bool{false, true} {
		t.Run(map[bool]string{false: "write", true: "flush"}[flush], func(t *testing.T) {
			f := fixtures(t)[0]
			p := filepath.Join(t.TempDir(), f.Name)
			if e := os.WriteFile(p, f.Warc, 0600); e != nil {
				t.Fatal(e)
			}
			o := options(failingSink{sentinel, flush}, p)
			defer testcheck.Close(t, o)
			if e := o.Run(context.Background()); !errors.Is(e, sentinel) {
				t.Fatalf("got %v", e)
			}
		})
	}
}

func TestArchiveSourceRetrieval(t *testing.T) {
	f := fixtures(t)[0]
	archive := filepath.Join(t.TempDir(), "archive#!.zip")
	file, e := os.Create(archive)
	if e != nil {
		t.Fatal(e)
	}
	zw := zip.NewWriter(file)
	w, e := zw.Create("inside/a#b.warc")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = w.Write(f.Warc); e != nil {
		t.Fatal(e)
	}
	if e = errors.Join(zw.Close(), file.Close()); e != nil {
		t.Fatal(e)
	}
	db, e := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	defer testcheck.Close(t, db)
	o := options(db, archive)
	o.FileWalker.Recursive = true
	if e = o.Run(t.Context()); e != nil {
		t.Fatal(e)
	}
	if e = o.Close(); e != nil {
		t.Fatal(e)
	}
	var ref string
	if e = db.Scan(t.Context(), "com,example)/ ", "com,example)/!", func(c *cdx.Capture) error {
		if c.GetSrt() == "response" {
			ref = c.GetRef()
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if ref == "" {
		t.Fatal("no indexed record")
	}
	l := loader.FileStorageLoader{}
	rec, e := l.RecordByStorageRef(t.Context(), ref)
	if e != nil {
		t.Fatal(e)
	}
	defer testcheck.Close(t, rec)
	r, e := rec.Block().(gowarc.PayloadBlock).PayloadBytes()
	if e != nil {
		t.Fatal(e)
	}
	body, e := io.ReadAll(r)
	if e != nil || !bytes.Contains(body, []byte("Hello replay")) {
		t.Fatalf("retrieval: %s %v", body, e)
	}
}

func TestPinnedSURTCompatibility(t *testing.T) {
	b, e := os.ReadFile("testdata/surt.json")
	if e != nil {
		t.Fatal(e)
	}
	var cases []struct {
		URL       string `json:"url"`
		Reference string `json:"reference"`
	}
	if e = json.Unmarshal(b, &cases); e != nil {
		t.Fatal(e)
	}
	differences := map[string]string{
		"http://example.com\\path":    "com,example)/path",
		"http://example.com/../a":     "com,example)/a",
		"http://example.com/%2e%2e/a": "com,example)/a",
	}
	for _, c := range cases {
		want := c.Reference
		if intentional, ok := differences[c.URL]; ok {
			want = intentional
		}
		if got := cdx.CanonicalKey(c.URL); got != want {
			t.Errorf("%q: got %q want %q", c.URL, got, want)
		}
	}
}

func TestInflatedMemberReusesPrefix(t *testing.T) {
	for _, n := range []int{500, 1000} {
		data := bytes.Repeat([]byte("abcdefg"), n)
		source := bytes.NewReader(data)
		cache, err := os.CreateTemp(t.TempDir(), "cache")
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, cache)
		m := inflatedMember{source: source, ctx: t.Context(), cache: cache}
		var b [7]byte
		for i := 0; i < n; i++ {
			for _, offset := range []int64{int64(i * 7), 0, int64(i * 7)} {
				if _, err := m.ReadAt(b[:], offset); err != nil || string(b[:]) != "abcdefg" {
					t.Fatalf("read at %d: %q %v", offset, b, err)
				}
			}
			if consumed := len(data) - source.Len(); consumed != (i+1)*7 {
				t.Fatalf("inflated %d bytes after %d records", consumed, i+1)
			}
		}
	}
}

func TestChunkedPostPayloadLength(t *testing.T) {
	const entity = "a=1&b=2"
	const block = "POST / HTTP/1.1\r\nHost: example.org\r\nContent-Type: application/x-www-form-urlencoded\r\nTransfer-Encoding: chunked\r\n\r\n3\r\na=1\r\n4\r\n&b=2\r\n0\r\nX-End: yes\r\n\r\n"
	sum := sha1.Sum([]byte(entity))
	digest := "sha1:" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	var source strings.Builder
	var lengths []int
	for _, field := range []string{"WARC-Payload-Digest: " + digest + "\r\n", ""} {
		start := source.Len()
		fmt.Fprintf(&source, "WARC/1.1\r\nWARC-Type: request\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-000000000001>\r\nWARC-Date: 2026-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\n%sContent-Type: application/http; msgtype=request\r\nContent-Length: %d\r\n\r\n%s", field, len(block), block)
		lengths = append(lengths, source.Len()-start)
		source.WriteString("\r\n\r\n")
	}
	file := strings.NewReader(source.String())
	reader, err := gowarc.NewReader(file, gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	o := IndexOptions{PostAppend: true}
	var offset int64
	for _, length := range lengths {
		rec, err := reader.Next()
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := o.captureRecord(file, rec, "input.warc", "input.warc")
		if err != nil {
			t.Fatal(err)
		}
		c, method, query := candidate.capture, candidate.method, candidate.query
		if c.Ple != int64(len(entity)) || c.Dig != digest || c.Cle != int64(len(block)) || c.Rle != int64(length) || c.Offset != offset || method != "POST" || query != entity {
			t.Fatalf("capture %v, request %s %q", c, method, query)
		}
		offset += int64(length + 4)
	}
}

// After the readable prefix, return the cache's write error once, then EOF.
// A force iterator which skips the error will mistake the next read for success.
type failingArchiveFS struct {
	afero.Fs
	failure error
}
type failingArchive struct {
	afero.File
	failure error
}

func (fs failingArchiveFS) Open(name string) (afero.File, error) {
	f, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return &failingArchive{f, fs.failure}, nil
}
func (f *failingArchive) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if err == io.EOF && f.failure != nil {
		err, f.failure = f.failure, nil
	}
	return n, err
}
func TestForceReturnsFinalRecordStorageFailure(t *testing.T) {
	data := []byte("WARC/1.1\r\nWARC-Type: resource\r\nWARC-Record-ID: <urn:uuid:10000000-0000-4000-8000-000000000001>\r\nWARC-Date: 2026-01-02T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\nContent-Length: 1000\r\n\r\npartial")
	for _, cause := range []error{syscall.EDQUOT, syscall.ENOSPC} {
		t.Run(cause.Error(), func(t *testing.T) {
			fs := failingArchiveFS{afero.NewMemMapFs(), &os.PathError{Op: "write", Path: "tmp-diskbuffer-test", Err: cause}}
			const path = "/input.warc"
			if err := afero.WriteFile(fs.Fs, path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			sink, err := cdx.NewOutput(&out, "-", "cdxj", "", false)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, sink)
			o := options(sink, path)
			o.FileWalker = filewalker.New(filewalker.WithFs(fs))
			o.Force, o.ContinueOnError = true, true
			defer testcheck.Close(t, o)
			err = o.Run(t.Context())
			if !errors.Is(err, cause) || out.Len() != 0 {
				t.Fatalf("got %v, output %q", err, out.String())
			}
		})
	}
}

type fullOnFlush struct{ cdx.Sink }

func (s fullOnFlush) Flush(context.Context) error { return syscall.ENOSPC }
func TestIndexReturnsFinalFlushError(t *testing.T) {
	o := options(fullOnFlush{}, filepath.Join("..", "..", "testdata", "warc", "empty.warc"))
	defer testcheck.Close(t, o)
	if err := o.Run(t.Context()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("expected ENOSPC, got %v", err)
	}
}
