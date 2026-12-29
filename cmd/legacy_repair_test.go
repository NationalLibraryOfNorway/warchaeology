// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base32"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func syntheticLabel(data string) string {
	sum := sha1.Sum([]byte(data))
	return "sha1:" + base32.StdEncoding.EncodeToString(sum[:])
}

func syntheticChunked(version string, id int, entity string) (string, string) {
	body := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(entity), entity)
	http := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + body
	return fmt.Sprintf("WARC/%s\r\nWARC-Type: response\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/%d\r\nContent-Type: application/http; msgtype=response\r\nWARC-Payload-Digest: %s\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", version, id, id, syntheticLabel(body), len(http), http), http
}

func TestLegacyRepairWorkflow(t *testing.T) {
	entity := strings.Repeat("abc", 2000)
	first, block := syntheticChunked("1.0", 1, entity)
	second, _ := syntheticChunked("1.1", 2, entity)
	third, _ := syntheticChunked("1.0", 3, entity)
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, []byte(first+second+third), 0600); err != nil {
		t.Fatal(err)
	}
	const legacy = "--legacy-chunked-digest"
	if err := executeCaptureCommand(t, "validate", src); err == nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "validate", legacy, src); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--lenient", "--strict"} {
		if err := executeCaptureCommand(t, "validate", legacy, mode, src); err == nil {
			t.Fatal("conflicting flags accepted")
		}
	}
	if err := executeCaptureCommand(t, "dedup", "--index-dir", t.TempDir(), "--output-dir", t.TempDir(), src); err == nil {
		t.Fatal("unrepaired input accepted")
	}
	for _, tc := range []struct {
		version             string
		compress, selective bool
		want                string
	}{
		{"", false, true, "1.0,1.1,1.0"}, {"1.0", true, false, "1.0,1.0,1.0"}, {"1.1", false, false, "1.1,1.1,1.1"},
	} {
		t.Run("version="+tc.version, func(t *testing.T) {
			out := t.TempDir()
			args := []string{"repair", "--one-to-one", "--output-dir", out, fmt.Sprintf("--compress=%t", tc.compress), "--keep-index", "--index-dir", t.TempDir(), src}
			if tc.selective {
				args = append(args, "--only=legacy-chunked-digest")
			}
			if tc.version != "" {
				args = append(args, "--warc-version", tc.version)
			}
			for range 2 {
				log := filepath.Join(t.TempDir(), "run.log")
				if err := executeCaptureCommand(t, append(args, "--log-file", log)...); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(log)
				if err != nil || !bytes.Contains(b, []byte("repaired=3")) || tc.selective && !bytes.Contains(b, []byte("legacyChunkedDigests=3")) {
					t.Fatalf("%v %s", err, b)
				}
			}
			path := filepath.Join(out, "input.warc")
			if tc.compress {
				path += ".gz"
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.compress {
				g, err := gzip.NewReader(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, g)
				data, err = io.ReadAll(g)
				if err != nil {
					t.Fatal(err)
				}
			}
			var versions []string
			for _, s := range strings.Split(string(data), "WARC/")[1:] {
				versions = append(versions, s[:3])
			}
			if strings.Join(versions, ",") != tc.want || bytes.Count(data, []byte(block)) != 3 || bytes.Count(data, []byte(syntheticLabel(entity))) != 3 {
				t.Fatalf("versions %v or changed HTTP block/digest", versions)
			}
			if err := executeCaptureCommand(t, "validate", path); err != nil {
				t.Fatal(err)
			}
			if tc.version == "" {
				dst := t.TempDir()
				if err := executeCaptureCommand(t, "dedup", "--one-to-one", "--compress=false", "--index-dir", t.TempDir(), "--output-dir", dst, path); err != nil {
					t.Fatal(err)
				}
				data, err = os.ReadFile(filepath.Join(dst, "input.warc"))
				if err != nil || bytes.Count(data, []byte("WARC-Type: revisit")) != 2 {
					t.Fatalf("missing revisits: %v", err)
				}
				checkRevisits(t, data, entity)
				if err := executeCaptureCommand(t, append(args, "--only=missing-digests")...); err == nil {
					t.Fatal("stale checkpoint reused")
				}
			}
		})
	}
}

func TestSelectiveRepairPreservesOtherMismatches(t *testing.T) {
	first, _ := syntheticChunked("1.0", 1, "one")
	second, _ := syntheticChunked("1.1", 2, "two")
	wrong := syntheticLabel("unrelated")
	second = strings.Replace(second, syntheticLabel("3\r\ntwo\r\n0\r\n\r\n"), wrong, 1)
	resource := strings.Replace(string(resourceWithBody(3, "three")), syntheticLabel("three"), wrong, 1)
	src := filepath.Join(t.TempDir(), "mixed.warc")
	if err := os.WriteFile(src, []byte(first+second+resource), 0600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	t.Setenv("WARC_ONLY", "legacy-chunked-digest")
	err := executeCaptureCommand(t, "repair", "--one-to-one", "--compress=false", "--output-dir", out, src)
	if err == nil {
		t.Fatal("unrelated mismatches must fail repair")
	}
	data, err := os.ReadFile(filepath.Join(out, "mixed.warc"))
	if err != nil || bytes.Count(data, []byte(wrong)) != 2 || !bytes.Contains(data, []byte(syntheticLabel("one"))) {
		t.Fatalf("unexpected corrected records: %v %s", err, data)
	}
}

func TestRepairSyntaxAndRawFallback(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		success   bool
	}{
		{"line endings", strings.Replace(string(resourceBytes(1)), "WARC/1.1\r\n", "WARC/1.1\n", 1), true},
		{"missing ID", strings.Replace(string(resourceBytes(1)), "WARC-Record-ID:", "X-Old-ID:", 1), true},
		{"unsupported version", strings.Replace(string(resourceBytes(1)), "WARC/1.1", "WARC/2.0", 1), false},
		{"discarded header", strings.Replace(string(resourceBytes(1)), "WARC-Type:", "invalid field\r\nWARC-Type:", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "in.warc")
			if err := os.WriteFile(src, []byte(tc.src), 0600); err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			err := executeCaptureCommand(t, "repair", "--one-to-one", "--compress=false", "--output-dir", out, src)
			if (err == nil) != tc.success {
				t.Fatalf("repair result: %v", err)
			}
			if tc.success {
				if err := executeCaptureCommand(t, "validate", filepath.Join(out, "in.warc")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	raw, _ := syntheticChunked("1.0", 1, "ok")
	raw = strings.Replace(raw, "2\r\nok", "z\r\nok", 1)
	src := filepath.Join(t.TempDir(), "in.warc")
	if err := os.WriteFile(src, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := executeCaptureCommand(t, "repair", "--only=legacy-chunked-digest", "--one-to-one", "--compress=false", "--output-dir", out, src); err == nil {
		t.Fatal("accepted broken framing")
	}
	b, err := os.ReadFile(filepath.Join(out, "in.warc"))
	if err != nil || !bytes.HasPrefix(b, []byte("WARC/1.0")) || !bytes.Contains(b, []byte("z\r\nok")) {
		t.Fatal("did not retain malformed block", err)
	}
}
