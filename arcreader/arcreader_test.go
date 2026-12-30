// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package arcreader

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klauspost/compress/gzip"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/whatwg-url/url"
	"github.com/spf13/afero"
)

var (
	testDataDir = filepath.Join("..", "testdata")
)

var testFiles = map[string]string{
	// from https://archive.org/details/SAMPLE_ARC_WHITEHOUSE
	"sample_arc_whitehouse": filepath.Join(testDataDir, "arc", "ARC-SAMPLE-20060928223931-00000-gojoblack.arc.gz"),
	"invalid-host":          filepath.Join(testDataDir, "arc", "invalid-host.arc"),
}

func TestArcReader(t *testing.T) {
	tests := []struct {
		name              string
		wantErr           bool
		warcRecordOptions []gowarc.WarcRecordOption
	}{
		{
			name: "sample_arc_whitehouse",
		},
		{
			name:    "invalid-host",
			wantErr: true,
		},
		{
			name: "invalid-host",
			warcRecordOptions: []gowarc.WarcRecordOption{
				gowarc.WithUrlParserOptions(url.WithLaxHostParsing()),
			},
		},
	}

	defaultWarcRecordOptions := []gowarc.WarcRecordOption{
		gowarc.WithBufferTmpDir(t.TempDir()),
		gowarc.WithStrictValidation(),
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// resolve test file path
			testFile, err := filepath.Abs(testFiles[test.name])
			if err != nil {
				t.Fatal(err)
			}

			warcRecordOptions := defaultWarcRecordOptions
			if test.warcRecordOptions != nil {
				warcRecordOptions = append(warcRecordOptions, test.warcRecordOptions...)
			}

			arcFileReader, err := NewArcFileReader(afero.NewReadOnlyFs(afero.NewOsFs()), testFile, 0, warcRecordOptions...)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			for record, err := range arcFileReader.Records() {
				if err != nil && !test.wantErr {
					t.Errorf("unexpected error: %v", err)
				}
				_ = record.Close()
			}
		})
	}
}

func TestArcReaderRejectsCorruptMemberCRC(t *testing.T) {
	corrupt, err := os.ReadFile(testFiles["sample_arc_whitehouse"])
	if err != nil {
		t.Fatal(err)
	}
	input := bytes.NewReader(corrupt)
	first, err := gzip.NewReader(input)
	if err != nil {
		t.Fatal(err)
	}
	first.Multistream(false)
	if _, err := io.Copy(io.Discard, first); err != nil {
		t.Fatal(err)
	}
	boundary := len(corrupt) - input.Len()
	corrupt = corrupt[:boundary]
	corrupt[boundary-8] ^= 1
	check, err := gzip.NewReader(bytes.NewReader(corrupt))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, check); !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("expected corrupt fixture, got %v", err)
	}
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, "corrupt.arc.gz", corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := NewArcFileReader(fs, "corrupt.arc.gz", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	rec, err := reader.Next()
	defer testcheck.Close(t, rec)
	if !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("Next() error = %v, want gzip.ErrChecksum", err)
	}
}

func TestArcReaderRejectsMultipleRecordsInGzipMember(t *testing.T) {
	const descriptor = "1 1 InternetArchive\nURL IP-address Archive-date Content-type Archive-length\n"
	const payload = "example.org.\t60\tIN\tA\t192.0.2.1\n"
	var compressed bytes.Buffer
	member := gzip.NewWriter(&compressed)
	_, err := fmt.Fprintf(member,
		"filedesc://test.arc 0.0.0.0 20260101000000 text/plain %d\n%s\n"+
			"dns:example.org 192.0.2.1 20260101000001 text/dns %d\n%s\n",
		len(descriptor), descriptor, len(payload), payload)
	if err := errors.Join(err, member.Close()); err != nil {
		t.Fatal(err)
	}
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, "combined.arc.gz", compressed.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := NewArcFileReader(fs, "combined.arc.gz", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	rec, err := reader.Next()
	defer testcheck.Close(t, rec)
	if err == nil || !strings.Contains(err.Error(), "after ARC record delimiter in gzip member") {
		t.Fatalf("Next() error = %v, want error for extra data in gzip member", err)
	}
	if rec.WarcRecord != nil {
		t.Fatal("Next() returned a record from a malformed gzip member")
	}
}

func TestArcReaderRejectsTrailingBytes(t *testing.T) {
	input, err := os.ReadFile(testFiles["sample_arc_whitehouse"])
	if err != nil {
		t.Fatal(err)
	}
	for name, tail := range map[string][]byte{
		"partial magic":  {0x1f, 0x8b, 0x08},
		"partial header": {0x1f, 0x8b, 0x08, 0, 0},
		"unrecognized":   []byte("trailing garbage"),
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			if err := afero.WriteFile(fs, "trailing.arc.gz", append(bytes.Clone(input), tail...), 0600); err != nil {
				t.Fatal(err)
			}
			reader, err := NewArcFileReader(fs, "trailing.arc.gz", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, reader)
			for record, err := range reader.Records() {
				if err != nil {
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("expected truncated ARC error, got %v", err)
					}
					return
				}
				if err := record.Close(); err != nil {
					t.Fatal(err)
				}
			}
			t.Fatal("trailing bytes were accepted as clean EOF")
		})
	}
}

func TestARCPhysicalReadFailure(t *testing.T) {
	for _, data := range []string{"dns:example.org 192.0.2.1 20260101000001 text/dns 6\nabc", "\x1f\x8b\x08"} {
		u := &unmarshaler{version: 1, retain: true}
		input := io.MultiReader(strings.NewReader(data), iotest.ErrReader(io.ErrUnexpectedEOF))
		rec, _, _, err := u.Unmarshal(bufio.NewReader(input))
		if _, ok := errors.AsType[*gowarc.IncompleteRecordError](err); ok || !errors.Is(err, io.ErrUnexpectedEOF) || rec != nil {
			t.Fatalf("unexpected recovery after I/O failure: %v, %v", rec, err)
		}
	}
}

func TestARCPlainFinalDelimiterOptional(t *testing.T) {
	u := &unmarshaler{version: 1}
	rec, _, _, err := u.Unmarshal(bufio.NewReader(strings.NewReader("dns:example.org 192.0.2.1 20260101000001 text/dns 3\nabc")))
	if err != nil {
		t.Fatal(err)
	}
	testcheck.Close(t, rec)
}

func TestArchivedFTPTarget(t *testing.T) {
	const target = "ftp://example.org/archive.txt"
	u := &unmarshaler{version: 1}
	rec, _, _, err := u.Unmarshal(bufio.NewReader(strings.NewReader(target + " 192.0.2.1 20260101000001 text/plain 3\nabc\n")))
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, rec)
	if got := rec.WarcHeader().Get(gowarc.WarcTargetURI); got != target {
		t.Fatalf("target URI = %q, want %q", got, target)
	}
}
