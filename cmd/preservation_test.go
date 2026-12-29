// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"path/filepath"
	"strings"
	"testing"
)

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
