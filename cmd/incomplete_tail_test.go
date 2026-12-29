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

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func tailMember(t *testing.T, data []byte) []byte {
	t.Helper()
	return tailMemberLevel(t, data, gzip.DefaultCompression)
}

func tailMemberLevel(t *testing.T, data []byte, level int) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// End a flushed, non-final DEFLATE block with a reserved block type.
// Leave unread bytes including a false gzip signature after the damage.
func corruptDeflate(t *testing.T, record []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(record[:bytes.Index(record, []byte("abcdef"))+3]); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(buf.Bytes())
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return append(bad, "\x07junk\x1f\x8b\x08invalid"...)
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
		deflate := corruptDeflate(t, last)
		warc := command != "convert arc"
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
			{"deflate-drop", "drop", deflate, true, warc, false, ""},
			{"deflate-reject", "reject", deflate, true, false, false, ""},
			{"deflate-salvage", "salvage", deflate, true, false, false, ""},
			{"deflate-middle", "drop", bytes.Join([][]byte{deflate, compressed}, nil), true, false, false, ""},
			{"deflate-plain", "drop", bytes.Join([][]byte{deflate, last}, nil), true, false, false, ""},
			{"checksum-drop", "drop", corrupt, true, warc, false, ""},
			{"checksum-middle", "drop", bytes.Join([][]byte{corrupt, compressed}, nil), true, false, false, ""},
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
				log := filepath.Join(t.TempDir(), "run.log")
				err := executeCaptureCommand(t, append(args, "--log-file", log)...)
				if (err == nil) != tc.publish {
					t.Fatalf("expected success=%t, got %v", tc.publish, err)
				}
				names, e := filepath.Glob(filepath.Join(out, "*.warc"))
				if e != nil || (len(names) == 1) != tc.publish {
					t.Fatalf("output %v: %v, command: %v", names, e, err)
				}
				if !tc.publish {
					return
				}
				data, e := os.ReadFile(log)
				if e != nil {
					t.Fatal(e)
				}
				events := string(data)
				counts := "dropped=1 salvaged=0"
				if tc.policy == "salvage" {
					counts = "dropped=0 salvaged=1"
				}
				for _, want := range []string{"level=WARN", "action=" + tc.policy, "errors=0 " + counts, "failedFiles=0"} {
					if !strings.Contains(events, want) {
						t.Fatalf("missing %q in %s", want, events)
					}
				}
				if tc.name == "deflate-drop" || tc.name == "checksum-drop" {
					span := fmt.Sprintf("offset=%d size=%d ", len(input)-len(tc.data), len(tc.data))
					if !strings.Contains(events, span) || !strings.Contains(events, fmt.Sprintf("skippedBytes=%d ", len(tc.data))) {
						t.Fatalf("missing dropped range %s in %s", span, events)
					}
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

func TestTruncatedGzipMember(t *testing.T) {
	// Truncate inside a stored DEFLATE block. Its declared length is large
	// enough for the decoder to consume the entire following record as data.
	body := strings.Repeat("x", 4096)
	member := tailMemberLevel(t, resourceWithBody(2, body), gzip.NoCompression)
	header, _, ok := bytes.Cut(member, []byte(body))
	if !ok {
		t.Fatal("missing stored block")
	}
	first := tailMember(t, resourceWithBody(1, "first"))
	short := append(first, member[:len(header)+3]...)
	last := resourceWithBody(3, "last")
	suffixes := map[string][]byte{
		"final":  nil,
		"gzip":   tailMember(t, last),
		"stored": tailMemberLevel(t, last, gzip.NoCompression),
		"plain":  last,
	}
	for _, command := range []string{"convert warc", "repair"} {
		for _, policy := range []string{"drop", "salvage"} {
			for name, suffix := range suffixes {
				t.Run(command+"/"+policy+"/"+name, func(t *testing.T) {
					src := filepath.Join(t.TempDir(), "input.warc.gz")
					if err := os.WriteFile(src, bytes.Join([][]byte{short, suffix}, nil), 0600); err != nil {
						t.Fatal(err)
					}
					out, log := t.TempDir(), filepath.Join(t.TempDir(), "run.log")
					args := append(strings.Fields(command), "--one-to-one", "--compress=false", "--min-disk-free=0",
						"--output-dir", out, "--log-file", log, "--incomplete-tail="+policy, src)
					err := executeCaptureCommand(t, args...)
					files, e := os.ReadDir(out)
					if e != nil {
						t.Fatal(e)
					}
					if suffix == nil {
						if err != nil || len(files) != 1 {
							t.Fatalf("final member: %v, output %v", err, files)
						}
						return
					}
					want := fmt.Sprintf("offset %d", len(short))
					if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), want) || len(files) != 0 {
						t.Fatalf("expected rejection at %s without output, got %v, output %v", want, err, files)
					}
					data, e := os.ReadFile(log)
					if e != nil || !bytes.Contains(data, []byte("dropped=0 salvaged=0 skippedBytes=0")) {
						t.Fatalf("unexpected recovery counters: %s, %v", data, e)
					}
				})
			}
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
		if e != nil || (err == nil) != (policy == "drop") || (len(files) > 0) != (policy == "drop") {
			t.Fatalf("%s output %v: %v, %v", policy, files, e, err)
		}
		if policy == "invalid" {
			continue
		}
		if policy == "salvage" && !errors.Is(err, io.ErrUnexpectedEOF) {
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
		if err != nil || e != nil || !bytes.Contains(saved, []byte(body+"\r\n\r\n")) || !bytes.Contains(saved, []byte(id)) || !bytes.Contains(saved, []byte("WARC-Truncated: time")) || bytes.Contains(saved, []byte("WARC-Payload-Digest:")) == short {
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

func TestTailDropDoesNotHideSkippedGap(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input.warc")
	input := bytes.Join([][]byte{resourceBytes(1), []byte("junk"), resourceBytes(2), []byte("WARC")}, nil)
	if err := os.WriteFile(src, input, 0600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "run.log")
	err := executeCaptureCommand(t, "convert", "warc", "--one-to-one", "--min-disk-free=0", "--output-dir", t.TempDir(), "--log-file", log, "--force", "--incomplete-tail=drop", src)
	var gap *gowarc.SkippedBytesError
	if !errors.As(err, &gap) || gap.Count != 4 {
		t.Fatalf("expected skipped gap, got %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil || !bytes.Contains(data, []byte("errors=1 dropped=1 salvaged=0 skippedBytes=8 ")) {
		t.Fatalf("unexpected recovery totals: %v %s", err, data)
	}
}
