// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreserveEmbeddedFields(t *testing.T) {
	// Include a valid field after the failing one and noncanonical spacing.
	const block = "Title: =?Windows-1252?Q?Caf=E9?=\r\nExtra:    keep all bytes\r\n\r\n"
	raw := strings.NewReplacer("resource", "metadata", "text/plain", "application/warc-fields", "WARC-Payload-Digest:", "WARC-Block-Digest:").Replace(string(resourceWithBody(1, block)))
	src := syntheticFile(t, raw)
	for _, mode := range []string{"--strict=false", "--lenient", "--strict"} {
		err := executeCaptureCommand(t, "validate", mode, src)
		if (err != nil) != (mode == "--strict") {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	data, log := runSelection(t, src, true)
	if data != raw || !strings.Contains(log, "category=embedded-warc-fields") || !strings.Contains(log, "blockChanged=false") || strings.Count(log, fmt.Sprintf("%x", sha256.Sum256([]byte(block)))) != 2 || !strings.Contains(log, "repaired=0") {
		t.Fatalf("%q %s", data, log)
	}
	data, log = runSelection(t, src, false, "--only=warc-fields")
	if data != raw || !strings.Contains(log, "blockChanged=false") {
		t.Fatalf("%q %s", data, log)
	}
	// Even a parseable field must not silently lose whitespace.
	const spaced = "Foo:    preserve spaces\n"
	input := strings.NewReplacer("resource", "metadata", "text/plain", "application/warc-fields", "WARC-Payload-Digest:", "WARC-Block-Digest:").Replace(string(resourceWithBody(2, spaced)))
	data, log = runSelection(t, syntheticFile(t, input), false, "--only=warc-fields")
	if data != input || !strings.Contains(log, "refused changes beyond") {
		t.Fatalf("%q %s", data, log)
	}
}

func TestPreserveMissingTarget(t *testing.T) {
	body := strings.Repeat("abc", 2000)
	target := "WARC-Target-URI: https://example.org/1\r\n"
	raw := strings.Replace(string(resourceWithBody(1, body)), target, "", 1)
	src := syntheticFile(t, raw+string(resourceWithBody(2, body)))
	idx := t.TempDir()
	for _, permitted := range []bool{false, true, true, false} {
		log := filepath.Join(t.TempDir(), "log")
		err := executeCaptureCommand(t, "validate", src, "--log-file", log, "--index-dir", idx, "--keep-index", fmt.Sprintf("--strict=%t", !permitted))
		if (err == nil) != permitted || permitted && !strings.Contains(readText(t, log), "warnings=1") {
			t.Fatalf("allowed=%t: %v %s", permitted, err, readText(t, log))
		}
	}
	repaired, log := runSelection(t, src, true)
	if strings.Contains(repaired, target) || !strings.Contains(log, "category=warc-metadata") {
		t.Fatal(log)
	}
	out := t.TempDir()
	if err := executeCaptureCommand(t, "dedup", "--one-to-one", "--compress=false", "--index-dir", t.TempDir(), "--output-dir", out, syntheticFile(t, repaired)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(out, "source.warc")
	if data := readText(t, path); strings.Contains(data, target) || strings.Contains(data, "WARC-Type: revisit") || strings.Count(data, body) != 2 {
		t.Fatal("missing target became a donor or changed")
	}
	if err := executeCaptureCommand(t, "validate", path); err != nil {
		t.Fatal(err)
	}
	if executeCaptureCommand(t, "validate", "--strict", path) == nil {
		t.Fatal("lost original defect")
	}
	for _, broken := range []string{strings.Replace(raw, syntheticLabel(body), syntheticLabel("wrong"), 1), strings.Replace(raw, "WARC-Date:", "X-Date:", 1), raw[:len(raw)-20]} {
		if executeCaptureCommand(t, "validate", syntheticFile(t, broken)) == nil {
			t.Fatal("suppressed independent failure")
		}
	}
}

func TestUnverifiedPayload(t *testing.T) {
	const block = "HTTP/1.1 200 OK\r\nContent-Length: -\r\n\r\nhello"
	raw := strings.NewReplacer("resource", "response", "text/plain", "application/http; msgtype=response").Replace(string(resourceWithBody(1, block)))
	for _, bad := range []bool{false, true} {
		input := raw
		if bad {
			input = strings.Replace(raw, "Content-Type:", "WARC-Block-Digest: "+syntheticLabel("wrong")+"\r\nContent-Type:", 1)
		}
		log := filepath.Join(t.TempDir(), "log")
		err := executeCaptureCommand(t, "validate", "--log-file", log, syntheticFile(t, input))
		text := readText(t, log)
		if (err != nil) != bad || !strings.Contains(text, "warnings=2 rawBlocks=1 unverifiedPayloadDigests=1") || !strings.Contains(text, "category=unverified-payload-digest") || strings.Contains(text, "category=digest-mismatch") != bad {
			t.Fatalf("%v: %s", err, text)
		}
	}
}

func TestMigrationMetadata(t *testing.T) {
	const target = "WARC-Target-URI: https://example.org/1\r\n"
	const body = "unchanged bytes"
	raw := string(resourceWithBody(1, body))
	for _, tc := range []struct{ name, old, replacement, category string }{
		{"invalid target", target, "WARC-Target-URI: http://[bad\r\n", "warc-metadata"},
		{"duplicate target", target, target + target, "warc-metadata"},
		{"recommended type", "Content-Type: text/plain\r\n", "", "warc-metadata"},
		{"prohibited", target, target + "WARC-Filename: example\r\n", "warc-metadata"},
		{"extension", "resource", "My-Archive-Type", "unknown-record-type"},
		{"revisit", "resource", "revisit", "record-relationship"},
		{"continuation", "resource", "continuation", "record-relationship"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(raw, tc.old, tc.replacement, 1)
			src := syntheticFile(t, input)
			if err := executeCaptureCommand(t, "validate", src); err != nil {
				t.Fatal(err)
			}
			if executeCaptureCommand(t, "validate", "--strict", src) == nil {
				t.Fatal("strict accepted defect")
			}
			repaired, log := runSelection(t, src, true)
			if !strings.Contains(log, "category="+tc.category) || !strings.Contains(repaired, tc.replacement) || !strings.HasSuffix(repaired, body+"\r\n\r\n") {
				t.Fatalf("%q %s", repaired, log)
			}
			for _, command := range [][]string{{"convert", "warc"}, {"dedup", "--add-missing-digests", "--index-dir", t.TempDir()}} {
				out := t.TempDir()
				if err := executeCaptureCommand(t, append(command, "--output-dir", out, "--one-to-one", "--compress=false", src)...); err != nil {
					t.Fatal(err)
				}
				copied := readText(t, filepath.Join(out, "source.warc"))
				if !strings.Contains(copied, tc.replacement) || !strings.HasSuffix(copied, body+"\r\n\r\n") || command[0] == "dedup" && strings.Contains(copied, "WARC-Block-Digest:") {
					t.Fatalf("%v: %q", command, copied)
				}
			}
		})
	}
}

func TestMigrationRequiresIntegrity(t *testing.T) {
	raw := strings.Replace(string(resourceWithBody(1, "data")), "WARC-Target-URI:", "X-Target:", 1)
	for _, field := range []string{"WARC-Type", "WARC-Date", "WARC-Record-ID", "Content-Length", "WARC-Payload-Digest"} {
		start := strings.Index(raw, field+":")
		line := raw[start : start+strings.Index(raw[start:], "\r\n")+2]
		if field != "WARC-Payload-Digest" && executeCaptureCommand(t, "validate", syntheticFile(t, strings.Replace(raw, line, "", 1))) == nil {
			t.Errorf("missing %s", field)
		}
		for _, replacement := range []string{line + line, field + ": invalid value\r\n"} {
			if executeCaptureCommand(t, "validate", syntheticFile(t, strings.Replace(raw, line, replacement, 1))) == nil {
				t.Errorf("accepted %q", replacement)
			}
		}
	}
	revisit := strings.Replace(raw, "resource", "revisit\r\nWARC-Profile: http://netpreserve.org/warc/1.1/revisit/identical-payload-digest", 1)
	if err := executeCaptureCommand(t, "validate", syntheticFile(t, strings.Replace(revisit, "WARC-Payload-Digest:", "X-Old:", 1))); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"sha1:ABC", "unknown:ABC"} {
		if executeCaptureCommand(t, "validate", syntheticFile(t, strings.Replace(revisit, syntheticLabel("data"), bad, 1))) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestResourceFieldsIntegrity(t *testing.T) {
	const body = "Title:    exact bytes\r\n\r\n"
	raw := strings.Replace(string(resourceWithBody(1, body)), "text/plain", "application/warc-fields", 1)
	src := syntheticFile(t, strings.Replace(raw, syntheticLabel(body), syntheticLabel("wrong"), 1))
	for _, strict := range []bool{false, true} {
		if executeCaptureCommand(t, "validate", fmt.Sprintf("--strict=%t", strict), src) == nil {
			t.Errorf("accepted incorrect payload digest with strict=%t", strict)
		}
	}
	data, log := runSelection(t, src, true, "--only=incorrect-digests")
	if data != raw || !strings.Contains(log, "field=WARC-Payload-Digest") {
		t.Fatalf("%q %s", data, log)
	}
	if err := executeCaptureCommand(t, "validate", "--strict", syntheticFile(t, data)); err != nil {
		t.Fatal(err)
	}
}

func TestRawResourceFieldsSelection(t *testing.T) {
	const body = "Title: =?Windows-1252?Q?Caf=E9?=\r\n\r\n"
	raw := strings.Replace(string(resourceWithBody(1, body)), "text/plain", "application/warc-fields", 1)
	missing := strings.Replace(raw, "WARC-Payload-Digest: "+syntheticLabel(body)+"\r\n", "", 1)
	if err := executeCaptureCommand(t, "validate", syntheticFile(t, raw)); err != nil {
		t.Fatal(err)
	}
	data, log := runSelection(t, syntheticFile(t, raw), true)
	if !strings.Contains(log, "unverifiedPayloadDigests=1") || !strings.HasSuffix(data, body+"\r\n\r\n") {
		t.Fatalf("%q %s", data, log)
	}
	for _, tc := range []struct {
		only, input string
		success     bool
	}{
		{"missing-digests", missing, false}, {"incorrect-digests", raw, false},
		{"incorrect-digests", missing, true}, {"missing-digests", raw, true},
		{"missing-record-id", raw, true}, {"legacy-chunked-digest", raw, true},
		{"warc-fields,incorrect-digests", raw, false},
		{"missing-digests", strings.Replace(missing, "resource", "metadata", 1), true},
		{"missing-digests", strings.Replace(missing, "WARC-Date:", "WARC-Segment-Number: 1\r\nWARC-Date:", 1), true},
	} {
		t.Run(tc.only, func(t *testing.T) {
			data, log := runSelection(t, syntheticFile(t, tc.input), tc.success, "--only="+tc.only)
			if !strings.HasSuffix(data, body+"\r\n\r\n") || !strings.Contains(log, "rawBlocks=1") || strings.Contains(data, "WARC-Payload-Digest:") != (tc.input == raw) {
				t.Fatalf("%q %s", data, log)
			}
			if !tc.success && !strings.Contains(log, "errors=1") {
				t.Fatal(log)
			}
		})
	}
}

func TestResourceFieldsCombinedRepair(t *testing.T) {
	const before, after = "Foo: bar\n", "Foo: bar\r\n"
	raw := strings.Replace(string(resourceWithBody(1, before)), "text/plain", "application/warc-fields", 1)
	data, log := runSelection(t, syntheticFile(t, raw), true, "--only=warc-fields,incorrect-digests")
	if !strings.Contains(data, syntheticLabel(after)) || !strings.HasSuffix(data, after+"\r\n\r\n") || !strings.Contains(log, "dependent=true") {
		t.Fatalf("%q %s", data, log)
	}
	if err := executeCaptureCommand(t, "validate", "--strict", syntheticFile(t, data)); err != nil {
		t.Fatal(err)
	}
}
