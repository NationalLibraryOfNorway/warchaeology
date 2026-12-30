// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func syntheticFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.warc")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runSelection(t *testing.T, src string, success bool, args ...string) (string, string) {
	t.Helper()
	out := t.TempDir()
	log := filepath.Join(t.TempDir(), "repair.log")
	base := []string{"repair", src, "--output-dir", out, "--one-to-one", "--compress=false", "--log-file", log}
	err := executeCaptureCommand(t, append(base, args...)...)
	if (err == nil) != success {
		t.Fatalf("%v result %v, log %s", args, err, readText(t, log))
	}
	return readText(t, filepath.Join(out, "source.warc")), readText(t, log)
}

func TestSelectivePreservation(t *testing.T) {
	first, body := syntheticChunked("1.0", 1, "hello")
	first = strings.Replace(first, "WARC-Type: response\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-000000000001>", "X-A: first\r\nWARC-Type:    response\r\nX-A: second", 1)
	second, other := syntheticChunked("1.1", 2, "other")
	wrong := syntheticLabel("wrong")
	second = strings.Replace(second, syntheticLabel("5\r\nother\r\n0\r\n\r\n"), wrong, 1)
	src := syntheticFile(t, first+second)
	const only = "--only=legacy-chunked-digest"
	data, log := runSelection(t, filepath.Dir(src), false, only)
	if !strings.HasPrefix(data, "WARC/1.0\r\nX-A: first\r\nWARC-Type: response\r\nX-A: second") || !strings.Contains(data, "WARC/1.1") || strings.Count(data, "WARC-Record-ID:") != 1 || strings.Contains(data, "WARC-Block-Digest:") || !strings.Contains(data, wrong) || !strings.Contains(data, syntheticLabel("hello")) || !strings.Contains(data, body) || !strings.Contains(data, other) || !strings.Contains(log, "unselected=2") || !strings.Contains(log, "repairs=1") {
		t.Fatalf("%s\n%s", data, log)
	}
	repaired := syntheticFile(t, data)
	if executeCaptureCommand(t, "validate", repaired) == nil {
		t.Fatal("expected remaining validation findings")
	}
	again, log := runSelection(t, repaired, false, only)
	if again != data || !strings.Contains(log, "repairs=0") {
		t.Fatal(log)
	}
}

func TestSelectiveFlags(t *testing.T) {
	src := syntheticFile(t, string(resourceBytes(1)))
	for _, bad := range []string{"--only=", "--only=,syntax", "--only=syntax,", "--only=unknown", "--legacy-chunked-digest", "--strict", "--lenient", "--force", "--warc-version=1.0", "--incomplete-tail=drop", "--incomplete-tail=salvage"} {
		if err := executeCaptureCommand(t, "repair", src, "--output-dir", t.TempDir(), "--only=syntax", bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if err := executeCaptureCommand(t, "repair", src, "--output-dir", t.TempDir(), "--only="); err == nil {
		t.Fatal("empty selection accepted")
	}
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("only: [missing-digests, syntax]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data, log := runSelection(t, src, true, "--config", config)
	if !strings.Contains(data, "WARC-Block-Digest:") || !strings.Contains(log, "only=missing-digests,syntax") {
		t.Fatal(log)
	}
}

func TestSelectiveCombinations(t *testing.T) {
	wrong := syntheticLabel("wrong")
	r := strings.Replace(string(resourceWithBody(1, "abc")), syntheticLabel("abc"), wrong, 1)
	r = strings.Replace(r, "WARC-Record-ID:", "X-Previous:", 1)
	r = strings.Replace(r, "Content-Length: 3", "Content-Length: 03", 1)
	r = strings.Replace(r, "WARC/1.1\r\n", "WARC/1.1\n", 1)
	src := syntheticFile(t, r)
	for _, tc := range []struct {
		only               string
		id, block, correct bool
		repaired           int
	}{
		{"missing-record-id", true, false, false, 1},
		{"missing-digests", false, true, false, 1},
		{"incorrect-digests", false, false, true, 1},
		{"content-length", false, false, false, 0},
		{"syntax", false, false, false, 1},
		{"missing-record-id,missing-digests,incorrect-digests,syntax,content-length", true, true, true, 1},
	} {
		data, log := runSelection(t, src, tc.id && tc.correct, "--only="+tc.only)
		if strings.Contains(data, "WARC-Record-ID:") != tc.id || strings.Contains(data, "WARC-Block-Digest:") != tc.block || strings.Contains(data, wrong) == tc.correct || !strings.Contains(data, "Content-Length: 03\r") || !strings.Contains(log, fmt.Sprintf("repaired=%d", tc.repaired)) {
			t.Fatalf("%s\n%s\n%s", tc.only, data, log)
		}
	}
}

func TestSelectiveFields(t *testing.T) {
	body := "Foo: bar\n"
	r := strings.Replace(string(resourceWithBody(1, body)), "resource", "metadata", 1)
	r = strings.Replace(r, "text/plain", "application/warc-fields", 1)
	r = strings.Replace(r, "WARC-Payload-Digest: "+syntheticLabel(body), "WARC-Block-Digest: "+syntheticLabel("wrong"), 1)
	src := syntheticFile(t, r)
	data, log := runSelection(t, src, true, "--only=warc-fields")
	if !strings.Contains(data, "Content-Length: 10\r") || !strings.Contains(data, syntheticLabel("Foo: bar\r\n")) || !strings.Contains(log, "dependentRepairs=2") || !strings.Contains(log, "Pre-existing digest mismatch") {
		t.Fatalf("%s %s", data, log)
	}
	data, log = runSelection(t, src, false, "--only=syntax")
	if !strings.Contains(data, body) || !strings.Contains(log, "unselected=2") {
		t.Fatalf("%s %s", data, log)
	}
}

func TestSelectiveHooksAndResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook")
	}
	raw, _ := syntheticChunked("1.0", 1, "ok")
	raw = strings.Replace(raw, "2\r\nok", "z\r\nok", 1)
	src := syntheticFile(t, raw)
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \"${WARC_ERROR_COUNT:-0} ${WARC_WARNING_COUNT:-0}\" > \"$0.count\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for selection, unselected := range map[string]int{"missing-record-id": 1, "incorrect-digests": 0} {
		out, index := t.TempDir(), t.TempDir()
		for i := range 2 {
			log := filepath.Join(t.TempDir(), "log")
			args := []string{"repair", src, "--output-dir", out, "--one-to-one", "--keep-index", "--index-dir", index, "--close-input-file-hook", hook, "--log-file", log}
			if i == 0 {
				args = append(args, "--only="+selection+",content-length", "--only="+selection)
			} else {
				args = append(args, "--only=content-length,"+selection)
			}
			err := executeCaptureCommand(t, args...)
			want := 1 - unselected
			text := readText(t, log)
			if (err == nil) != (want == 0) || readText(t, hook+".count") != fmt.Sprintln(want, 2) || !strings.Contains(text, fmt.Sprintf("unselected=%d", unselected)) || i == 1 && !strings.Contains(text, "Skipped already converted file") {
				t.Fatalf("err %v %s", err, text)
			}
		}
	}
}

func TestSelectiveDependentFailure(t *testing.T) {
	const body = "Foo: bar\n"
	r := strings.Replace(string(resourceWithBody(1, body)), "resource", "metadata", 1)
	r = strings.Replace(r, "text/plain", "application/warc-fields", 1)
	r = strings.Replace(r, "WARC-Payload-Digest: "+syntheticLabel(body), "WARC-Block-Digest: unsupported:abc", 1)
	src := syntheticFile(t, r)
	for _, tc := range []struct {
		only    string
		success bool
	}{
		{"warc-fields", false}, {"incorrect-digests", false}, {"missing-record-id", false},
	} {
		data, _ := runSelection(t, src, tc.success, "--only="+tc.only)
		if data != r {
			t.Fatalf("unexpected change: %s", data)
		}
	}
}

func checkRevisits(t *testing.T, data []byte, entity string) {
	t.Helper()
	reader, err := gowarc.NewReader(bytes.NewReader(data), gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	var donor gowarc.WarcRecord
	resolved := 0
	for rec, err := range reader.Records() {
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, rec)
		r := rec.WarcRecord
		switch r.Type() {
		case gowarc.Response:
			donor = r
		case gowarc.Revisit:
			if donor == nil || r.WarcHeader().GetId(gowarc.WarcRefersTo) != donor.RecordId() {
				t.Fatal("unresolved donor")
			}
			merged, err := r.Merge(donor)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, merged)
			raw, err := merged.Block().(gowarc.PayloadBlock).PayloadBytes()
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(raw)
			if err != nil || string(b) != entity {
				t.Fatalf("incorrect revisit payload: %v", err)
			}
			resolved++
		}
	}
	if resolved != 2 {
		t.Fatal(resolved)
	}
	_, log := runSelection(t, syntheticFile(t, string(data)), true, "--only=legacy-chunked-digest")
	if !strings.Contains(log, "warc recover --verify-payloads") {
		t.Fatal(log)
	}
}

func TestRepairPreservesMalformedRequest(t *testing.T) {
	const block = "GET /bad%zz HTTP/1.1\r\nHost: example.org\r\n\r\n"
	raw := strings.Replace(string(resourceWithBody(1, block)), "resource", "request", 1)
	raw = strings.Replace(raw, "text/plain", "application/http; msgtype=request", 1)
	raw = strings.Replace(raw, "WARC-Payload-Digest: "+syntheticLabel(block)+"\r\n", "", 1)
	src := syntheticFile(t, raw)
	for _, args := range [][]string{nil, {"--only=legacy-chunked-digest"}, {"--only=missing-record-id"}} {
		data, log := runSelection(t, src, true, args...)
		if !strings.Contains(data, block+"\r\n\r\n") || strings.Count(log, "retained raw block") != 1 || !strings.Contains(log, "errors=0") {
			t.Fatalf("%v: %s %s", args, data, log)
		}
	}
	data, _ := runSelection(t, src, false, "--only=missing-digests")
	if !strings.Contains(data, block) || strings.Contains(data, "WARC-Payload-Digest:") {
		t.Fatal(data)
	}
}

func TestRepairPublication(t *testing.T) {
	valid := string(resourceWithBody(1, "first"))
	broken := strings.Replace(string(resourceWithBody(2, "second")), "WARC-Type:", "lost field\r\nWARC-Type:", 1)
	for _, identity := range []bool{false, true} {
		for _, only := range []string{"", "syntax", "incorrect-digests"} {
			out := t.TempDir()
			args := []string{"repair", syntheticFile(t, valid+broken), "--output-dir", out, fmt.Sprintf("--one-to-one=%t", identity)}
			if only != "" {
				args = append(args, "--only="+only)
			}
			if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "cannot safely reconstruct") {
				t.Fatalf("%v: %v", args, err)
			}
			if err := filepath.WalkDir(out, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".warc") || strings.HasSuffix(path, ".warc.gz")) {
					t.Errorf("published partial output %s", path)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRepairDependentRollback(t *testing.T) {
	const body = "Foo: bar\n"
	r := strings.NewReplacer("resource", "metadata", "text/plain", "application/warc-fields", "WARC-Record-ID:", "X-Previous:", "WARC-Payload-Digest: "+syntheticLabel(body), "WARC-Block-Digest: unsupported:abc").Replace(string(resourceWithBody(1, body)))
	data, log := runSelection(t, syntheticFile(t, r), false)
	if !strings.Contains(data, "WARC-Record-ID:") || !strings.HasSuffix(data, body+"\r\n\r\n") || !strings.Contains(log, "unsupported digest") {
		t.Fatalf("%s %s", data, log)
	}
	data, log = runSelection(t, syntheticFile(t, r), false, "--only=warc-fields,missing-record-id")
	if data != r || !strings.Contains(log, "missing required field: WARC-Record-ID") || !strings.Contains(log, "repaired=0") {
		t.Fatalf("%s\n%s", data, log)
	}
}

func TestRepairHTTPHeaderTerminator(t *testing.T) {
	const raw = "HTTP/1.1 204 No Content\r\nX-Test: yes\r\n"
	r := strings.NewReplacer("resource", "response", "text/plain", "application/http; msgtype=response", "WARC-Payload-Digest:", "WARC-Block-Digest:").Replace(string(resourceWithBody(1, raw)))
	preserved, log := runSelection(t, syntheticFile(t, r), true)
	if !strings.HasSuffix(preserved, raw+"\r\n\r\n") || !strings.Contains(log, "blockChanged=false") {
		t.Fatalf("%s %s", preserved, log)
	}
	data, log := runSelection(t, syntheticFile(t, r), true, "--only=syntax")
	if !strings.Contains(log, "blockChanged=true") || !strings.Contains(data, syntheticLabel(raw+"\r\n")) || !strings.Contains(data, fmt.Sprintf("Content-Length: %d\r\n", len(raw)+2)) || !strings.Contains(log, "dependentRepairs=2") || !strings.HasSuffix(data, raw+"\r\n\r\n\r\n") {
		t.Fatalf("%s\n%s", data, log)
	}
	if err := executeCaptureCommand(t, "validate", syntheticFile(t, data)); err != nil {
		t.Fatal(err)
	}
}

func TestSelectiveDuplicateDigest(t *testing.T) {
	r, _ := syntheticChunked("1.1", 1, "test")
	r = strings.Replace(r, "WARC-Payload-Digest:", "WARC-Payload-Digest: "+syntheticLabel("other")+"\r\nWARC-Payload-Digest:", 1)
	data, log := runSelection(t, syntheticFile(t, r), false, "--only=incorrect-digests")
	if data != r || !strings.Contains(log, "repaired=0") {
		t.Fatalf("%s\n%s", data, log)
	}
}

func TestSelectiveNullConfig(t *testing.T) {
	src := syntheticFile(t, string(resourceWithBody(1, "abc")))
	for _, setting := range []string{"only:", "only: null", "ONLY: ~"} {
		t.Run(setting, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(config, []byte(setting+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			err := executeCaptureCommand(t, "repair", "--config", config, "--output-dir", out, src)
			if err == nil || !strings.Contains(err.Error(), "--only requires at least one category") {
				t.Fatalf("null selection: %v", err)
			}
			if files, err := os.ReadDir(out); err != nil || len(files) != 0 {
				t.Fatalf("unexpected output %v: %v", files, err)
			}
			data, _ := runSelection(t, src, true, "--config", config, "--only=syntax")
			if data != readText(t, src) {
				t.Fatal("CLI override did not preserve the input")
			}
			t.Setenv("WARC_ONLY", "syntax")
			data, _ = runSelection(t, src, true, "--config", config)
			if data != readText(t, src) {
				t.Fatal("environment override did not preserve the input")
			}
		})
	}
}

func TestSelectiveEmptyEnvironment(t *testing.T) {
	t.Setenv("WARC_ONLY", "")
	src := syntheticFile(t, string(resourceBytes(1)))
	err := executeCaptureCommand(t, "repair", src, "--output-dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "--only requires at least one category") {
		t.Fatalf("empty WARC_ONLY: %v", err)
	}

	data, log := runSelection(t, src, true, "--only=syntax")
	if strings.Contains(data, "WARC-Block-Digest:") || !strings.Contains(log, "only=syntax") {
		t.Fatalf("explicit --only did not override empty WARC_ONLY: %s", log)
	}
}

func TestSelectivePrecedenceAndCompletion(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("only: syntax\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARC_ONLY", "missing-digests")
	src := syntheticFile(t, string(resourceBytes(1)))
	for _, only := range []string{"", "content-length"} {
		args := []string{"--config", config}
		if only != "" {
			args = append(args, "--only="+only)
		}
		data, _ := runSelection(t, src, true, args...)
		if strings.Contains(data, "WARC-Block-Digest:") != (only == "") {
			t.Fatal(data)
		}
	}
	cmd, _, err := newTestApplication().Root.Find([]string{"repair"})
	if err != nil {
		t.Fatal(err)
	}
	complete, ok := cmd.GetFlagCompletionFunc("only")
	if !ok {
		t.Fatal("missing --only completion")
	}
	values, _ := complete(cmd, nil, "syntax,leg")
	if len(values) != 1 || !strings.HasPrefix(values[0], "syntax,legacy-chunked-digest\t") {
		t.Fatal(values)
	}
}

func TestLegacyValidationCheckpointIsolation(t *testing.T) {
	raw, _ := syntheticChunked("1.1", 1, "legacy")
	args := []string{"validate", "--keep-index", "--index-dir", t.TempDir(), syntheticFile(t, raw)}
	for _, legacy := range []bool{true, false, true, false} {
		err := executeCaptureCommand(t, append(args, fmt.Sprintf("--legacy-chunked-digest=%t", legacy))...)
		if (err == nil) != legacy {
			t.Fatalf("legacy=%t: %v", legacy, err)
		}
	}
}

func TestSelectiveHeaderNormalization(t *testing.T) {
	clean := string(resourceWithBody(1, "abc"))
	input := strings.Replace(clean, "WARC-Type: resource\r\n", "WARC-Type: resource\n", 1)
	for _, only := range []string{"syntax", "content-length"} {
		data, log := runSelection(t, syntheticFile(t, input), true, "--only="+only)
		if data != clean || strings.Contains(log, "repairs=1") != (only == "syntax") {
			t.Fatalf("%s\n%s", data, log)
		}
	}
}

func TestRepairKeepsFramingFinding(t *testing.T) {
	const body = "Foo: bar\n"
	raw := strings.NewReplacer("resource", "metadata", "text/plain", "application/warc-fields", "WARC-Payload-Digest:", "WARC-Block-Digest:").Replace(string(resourceWithBody(1, body)))
	src := syntheticFile(t, strings.TrimSuffix(raw, "\r\n")+string(resourceBytes(2)))
	data, log := runSelection(t, src, false, "--only=warc-fields")
	if !strings.Contains(data, syntheticLabel("Foo: bar\r\n")) || !strings.Contains(log, "invalid end of record marker") || !strings.Contains(log, "unselected=1") {
		t.Fatalf("%s\n%s", data, log)
	}
}
