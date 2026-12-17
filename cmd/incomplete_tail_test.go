// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/testcheck"
)

func tailMember(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestIncompleteTail(t *testing.T) {
	const descriptor = "1 1 InternetArchive\nURL IP-address Archive-date Content-type Archive-length\n"
	for _, command := range []string{"convert warc", "repair", "convert arc"} {
		first, last := resourceWithBody(1, "first"), resourceWithBody(2, "abcdef")
		signature := []byte("WARC")
		ext := ".warc"
		marker := "example.org/2"
		if command == "convert arc" {
			ext = ".arc"
			first = fmt.Appendf(nil, "filedesc://test.arc 0.0.0.0 20260101000000 text/plain %d\n%s\n", len(descriptor), descriptor)
			last = []byte("dns:example.org 192.0.2.1 20260101000001 text/dns 6\nabcdef\n")
			signature = []byte("http")
			marker = "dns:example.org"
		}
		short := last[:bytes.Index(last, []byte("abcdef"))+3]
		zero := short[:len(short)-3]
		compressed := tailMember(t, last)
		corrupt := bytes.Clone(compressed)
		corrupt[len(corrupt)-8] ^= 1
		for _, tc := range []struct {
			name, policy        string
			data                []byte
			gzip, publish, save bool
			body                string
		}{
			{"reject", "reject", short, false, false, false, ""},
			{"drop", "drop", short, false, true, false, ""},
			{"signature", "drop", signature, false, true, false, ""},
			{"no-header", "salvage", signature, false, false, false, ""},
			{"short", "salvage", short, false, true, true, "abc"},
			{"zero", "salvage", zero, false, true, true, ""},
			{"gzip-short", "salvage", tailMember(t, short), true, true, true, "abc"},
			{"trailer", "salvage", compressed[:len(compressed)-3], true, true, true, "abcdef"},
			{"non-final", "drop", append(tailMember(t, short), compressed...), true, false, false, ""},
			{"checksum", "salvage", corrupt, true, false, false, ""},
			{"garbage", "drop", []byte("trailing junk"), false, false, false, ""},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				input := first
				src := filepath.Join(t.TempDir(), "input"+ext)
				if tc.gzip {
					input = tailMember(t, first)
					src += ".gz"
				}
				input = bytes.Join([][]byte{input, tc.data}, nil)
				if err := os.WriteFile(src, input, 0600); err != nil {
					t.Fatal(err)
				}
				out := t.TempDir()
				args := append(strings.Fields(command), "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, "--incomplete-tail="+tc.policy, src)
				err := executeCaptureCommand(t, args...)
				if err == nil {
					t.Fatal("expected nonzero exit")
				}
				names, e := filepath.Glob(filepath.Join(out, "*.warc"))
				if e != nil || (len(names) == 1) != tc.publish {
					t.Fatalf("output %v: %v, command: %v", names, e, err)
				}
				if !tc.publish {
					return
				}
				if !strings.Contains(err.Error(), "action="+tc.policy) {
					t.Fatalf("missing action: %v", err)
				}
				reader, e := gowarc.Open(names[0], gowarc.ReaderConfig{})
				if e != nil {
					t.Fatal(e)
				}
				defer testcheck.Close(t, reader)
				var found, preceding bool
				for rec, e := range reader.Records() {
					if e != nil {
						t.Fatal(e)
					}
					defer testcheck.Close(t, rec)
					h := rec.WarcRecord.WarcHeader()
					if !strings.Contains(h.Get(gowarc.WarcTargetURI), marker) {
						preceding = preceding || rec.WarcRecord.Type() != gowarc.Warcinfo
						continue
					}
					found = true
					raw, e := rec.WarcRecord.Block().RawBytes()
					if e != nil {
						t.Fatal(e)
					}
					data, e := io.ReadAll(raw)
					if e != nil || string(data) != tc.body || len(rec.Validation) > 0 {
						t.Fatalf("body %q validation %v: %v", data, rec.Validation, e)
					}
					if len(data) < 6 {
						digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
						if h.Get(gowarc.WarcTruncated) != "unspecified" || h.Get(gowarc.WarcBlockDigest) != digest || h.Get(gowarc.WarcPayloadDigest) != digest {
							t.Fatalf("bad headers %v", h)
						}
					} else if h.Has(gowarc.WarcTruncated) || !h.Has(gowarc.WarcPayloadDigest) {
						t.Fatalf("bad framing repair %v", h)
					}
				}
				if !preceding || found != tc.save {
					t.Fatalf("preceding=%v found=%v want=%v", preceding, found, tc.save)
				}
			})
		}
	}
}

func TestSharedTailRecovery(t *testing.T) {
	for _, policy := range []string{"drop", "salvage", "invalid"} {
		src := filepath.Join(t.TempDir(), "input.warc")
		if err := os.WriteFile(src, append(resourceBytes(1), "WARC"...), 0600); err != nil {
			t.Fatal(err)
		}
		out, idx := t.TempDir(), t.TempDir()
		err := executeCaptureCommand(t, "convert", "warc", "--one-to-one=false", "--keep-index", "--index-dir", idx, "--min-disk-free=0", "--output-dir", out, "--incomplete-tail="+policy, src)
		files, e := os.ReadDir(out)
		if e != nil || err == nil || (len(files) > 0) != (policy == "drop") {
			t.Fatalf("%s output %v: %v, %v", policy, files, e, err)
		}
		if policy == "invalid" {
			continue
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("lost cause: %v", err)
		}
		checkpoints := openCommandCheckpoints(t, "convert", idx)
		result, e := checkpoints.GetFileStats(src)
		testcheck.Close(t, checkpoints)
		if e != nil || result != nil {
			t.Fatalf("unexpected checkpoint %v, %v", result, e)
		}
	}
}

func TestSalvageHTTP(t *testing.T) {
	const body = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ntest\r\n0\r\nX-Trailer: end\r\n\r\n"
	const id = "<urn:uuid:20add669-b781-4c66-977c-000000000012>"
	for _, short := range []bool{true, false} {
		src := filepath.Join(t.TempDir(), "input.warc")
		declared := len(body)
		if short {
			declared += 40
		}
		data := fmt.Appendf(nil, "WARC/1.1\r\nWARC-Type: response\r\nWARC-Record-ID: %s\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/12\r\nContent-Type: application/http; msgtype=response\r\nWARC-Truncated: time\r\nWARC-Payload-Digest: sha1:VFFI7ZOMWGN2MHCMBBZ5HEPJQ6MC7O6T\r\nContent-Length: %d\r\n\r\n%s", id, declared, body)
		if err := os.WriteFile(src, data, 0600); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		err := executeCaptureCommand(t, "convert", "warc", "--one-to-one", "--compress=false", "--min-disk-free=0", "--output-dir", out, "--incomplete-tail=salvage", src)
		saved, e := os.ReadFile(filepath.Join(out, "input.warc"))
		if err == nil || e != nil || !bytes.Contains(saved, []byte(body+"\r\n\r\n")) || !bytes.Contains(saved, []byte(id)) || !bytes.Contains(saved, []byte("WARC-Truncated: time")) || bytes.Contains(saved, []byte("WARC-Payload-Digest:")) == short {
			t.Fatalf("short=%t: %v, %v, %s", short, err, e, saved)
		}
	}
}

func TestSalvageRejectsAmbiguousRecord(t *testing.T) {
	for _, header := range []string{"WARC-Type: revisit", "WARC-Type: resource\r\nWARC-Segment-Number: 1", "WARC-Type: resource\r\nContent-Length: 6"} {
		src := filepath.Join(t.TempDir(), "input.warc")
		data := bytes.Replace(resourceWithBody(1, "abcdef"), []byte("WARC-Type: resource"), []byte(header), 1)
		if err := os.WriteFile(src, data[:len(data)-6], 0600); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		err := executeCaptureCommand(t, "repair", "--one-to-one", "--min-disk-free=0", "--output-dir", out, "--incomplete-tail=salvage", src)
		entries, e := os.ReadDir(out)
		if err == nil || e != nil || len(entries) > 0 {
			t.Fatalf("unexpected publication for %s: %v, %v, %v", header, err, e, entries)
		}
	}
}
