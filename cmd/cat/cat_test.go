// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cat

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

var (
	testDataDir = filepath.Join("..", "..", "testdata")
)

var testFiles = map[string]string{
	"empty":              filepath.Join(testDataDir, "warc", "empty.warc"),
	"single-record":      filepath.Join(testDataDir, "warc", "single-record.warc"),
	"samsung-with-error": filepath.Join(testDataDir, "warc", "samsung-with-error", "rec-33318048d933-20240317162652059-0.warc.gz"),
}

var tests = []struct {
	name string
	err  error
}{
	{
		name: "empty",
	},
	{
		name: "single-record",
	},
	{
		name: "samsung-with-error",
		err:  io.ErrUnexpectedEOF,
	},
}

// TestWriteWarcRecord tests the writeWarcRecord function.
func TestWriteWarcRecord(t *testing.T) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// capture testFile variable from outer scope
			test := test

			// resolve test file path
			testFile, err := filepath.Abs(testFiles[test.name])
			if err != nil {
				t.Fatal(err)
			}

			var want []byte
			var warcFileReader *gowarc.Reader

			if filepath.Ext(testFile) == ".gz" {
				f, err := os.Open(testFile)
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, f)

				gzipReader, err := gzip.NewReader(f)
				if err != nil {
					t.Fatal(err)
				}
				want, err = io.ReadAll(gzipReader)
				if !errors.Is(err, test.err) {
					t.Fatalf("read gzip fixture: %v, want %v", err, test.err)
				}
				if closeErr := gzipReader.Close(); closeErr != nil && !errors.Is(closeErr, test.err) {
					t.Fatal(closeErr)
				}

				_, err = f.Seek(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				err = gzipReader.Reset(f)
				if err != nil {
					t.Fatal(err)
				}

				// read uncompressed WARC file to get uncompressed offset
				warcFileReader, err = gowarc.NewReader(gzipReader, gowarc.ReaderConfig{}, gowarc.WithAddMissingDigest(false))
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := warcFileReader.Close(); err != nil && !errors.Is(err, test.err) {
						t.Errorf("close WARC reader: %v", err)
					}
				}()
			} else {
				// open WARC file reader
				warcFileReader, err = gowarc.Open(testFile, gowarc.ReaderConfig{}, gowarc.WithAddMissingDigest(false))
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, warcFileReader)

				want, err = os.ReadFile(testFile)
				if err != nil {
					t.Fatal(err)
				}
			}

			// print everything
			catWriter := &writer{
				showWarcHeader:     true,
				showProtocolHeader: true,
				showPayload:        true,
			}

			got := new(bytes.Buffer)
			var currentOffset int64

			for record, err := range warcFileReader.Records() {
				if err != nil {
					if !errors.Is(err, test.err) {
						t.Fatal(err)
					}
					break
				}

				err := catWriter.writeWarcRecord(got, record.WarcRecord)
				testcheck.Close(t, record)
				if err != nil {
					t.Errorf("writeWarcRecord() error = %v", err)
				}

				currentOffset = record.Offset + record.Size
			}

			want = want[:currentOffset]

			var n = 10
			for math.Min(float64(len(got.Bytes())), float64(len(want))) < float64(n) {
				n--
			}

			if !bytes.Equal(got.Bytes(), want) {
				t.Errorf(`writeWarcRecord() = want != got
want is %d bytes, got is %d bytes
	-- first bytes of want: --
%v
	-- first bytes of got: --
%v
	-- last bytes of want: --
%v
	-- last bytes of got: --
%v
`,
					len(want), len(got.Bytes()),
					want[:n],
					got.Bytes()[:n],
					want[len(want)-n:],
					got.Bytes()[len(got.Bytes())-n:])
			}
		})
	}
}

// gzipHeaderWriter accepts the gzip header and fails when the compressor
// flushes the small record during Close.
type gzipHeaderWriter struct{ bytes.Buffer }

func (w *gzipHeaderWriter) Write(p []byte) (int, error) {
	if w.Len() >= 10 {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}

func TestCompressedRecordReturnsFinalizationError(t *testing.T) {
	o := CatOptions{compress: true, writer: &writer{}}
	var dst gzipHeaderWriter
	err := o.handleRecord(&dst, gowarc.Record{})
	if !errors.Is(err, io.ErrClosedPipe) || dst.Len() != 10 {
		t.Fatalf("wrote %d bytes, got %v", dst.Len(), err)
	}
}

func TestChunkedOutput(t *testing.T) {
	const header = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n"
	const body = "2\r\nab\r\n1\r\nc\r\n0\r\nX-End: yes\r\n\r\n"
	b := gowarc.NewRecordBuilder(gowarc.Response)
	b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/")
	b.AddWarcHeader(gowarc.ContentType, "application/http; msgtype=response")
	if _, err := b.WriteString(header + body); err != nil {
		t.Fatal(err)
	}
	rec, _, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, rec)
	for _, tc := range []struct {
		writer writer
		want   string
	}{
		{writer{showProtocolHeader: true, showPayload: true}, header + body},
		{writer{showProtocolHeader: true}, header},
		{writer{showPayload: true}, "abc"},
	} {
		var out bytes.Buffer
		if err := tc.writer.writeWarcRecord(&out, rec); err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.want+CRLF+CRLF {
			t.Errorf("writer %+v: got %q", tc.writer, out.String())
		}
	}
}
