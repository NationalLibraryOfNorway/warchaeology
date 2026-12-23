// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v6"
)

func gzipFixture(t *testing.T, members ...[]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.warc.gz")
	var data []byte
	for _, m := range members {
		data = append(data, tailMember(t, m)...)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRejectSharedGzipMembers(t *testing.T) {
	a, b := resourceBytes(1), resourceBytes(2)
	src := gzipFixture(t, append(a, b...))
	for _, verify := range []bool{false, true} {
		flag := fmt.Sprintf("--verify-payloads=%t", verify)
		out := t.TempDir()
		if _, err := commandOutput(t, "redupe", src, flag, "--output-dir", out); !errors.Is(err, gowarc.ErrGzipMemberTrailingData) {
			t.Fatalf("redupe: %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, "2022")); !os.IsNotExist(err) {
			t.Fatalf("incomplete period published: %v", err)
		}
		reportPath := filepath.Join(t.TempDir(), "audit.json")
		err := executeCaptureCommand(t, "audit", filepath.Dir(src), flag, "--report", reportPath)
		report, readErr := os.ReadFile(reportPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err == nil || !bytes.Contains(report, []byte(`"scanComplete":false`)) {
			t.Fatalf("audit: %s %v", report, err)
		}
		dest := filepath.Join(t.TempDir(), "recovered")
		if _, err := commandOutput(t, "recover", filepath.Dir(src), flag, "--output-dir", dest); err == nil {
			t.Fatal("recovery accepted shared member")
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("recovery published: %v", err)
		}
	}
	for _, args := range [][]string{{"ls", "--force", "--lenient"}, {"validate"}, {"cat"}, {"index", "--index-file", filepath.Join(t.TempDir(), "test.cdxj")}, {"dedup", "--output-dir", t.TempDir(), "--index-dir", t.TempDir()}} {
		if _, err := commandOutput(t, append(args, src)...); !errors.Is(err, gowarc.ErrGzipMemberTrailingData) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	control := gzipFixture(t, a, b)
	if data, err := commandOutput(t, "cat", control); err != nil || !bytes.Equal(data, append(a, b...)) {
		t.Fatalf("aligned control: %d bytes, %v", len(data), err)
	}
}

func TestSequentialGzip(t *testing.T) {
	a, b := resourceBytes(1), resourceBytes(2)
	all := append(a, b...)
	for name, src := range map[string]string{
		"shared":  gzipFixture(t, all),
		"split":   gzipFixture(t, all[:25], all[25:len(a)+14], all[len(a)+14:]),
		"aligned": gzipFixture(t, a, b),
	} {
		t.Run(name, func(t *testing.T) {
			if err := executeCaptureCommand(t, "validate", "--sequential-gzip", src); err != nil {
				t.Fatal(err)
			}
			for _, command := range [][]string{{"convert", "warc"}, {"repair"}} {
				out := t.TempDir()
				if err := executeCaptureCommand(t, append(command, "--sequential-gzip", "--one-to-one", "--output-dir", out, src)...); err != nil {
					t.Fatal(err)
				}
				normalized := filepath.Join(out, filepath.Base(src))
				if data, err := commandOutput(t, "ls", "--fields=a", normalized); err != nil || bytes.Count(data, []byte("example.org/")) != 2 {
					t.Fatalf("default reader after %s: %s %v", command, data, err)
				}
			}
			data, err := commandOutput(t, "cat", "--sequential-gzip", "--compress", src)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "normalized.warc.gz")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := commandOutput(t, "cat", path); err != nil || !bytes.Equal(got, all) {
				t.Fatalf("cat round trip: %d bytes %v", len(got), err)
			}
			if got, err := commandOutput(t, "cat", "--sequential-gzip", "--nth=2", "--record-type=resource", src); err != nil || !bytes.Equal(got, b) {
				t.Fatalf("cat selection: %d bytes %v", len(got), err)
			}
			data, err = commandOutput(t, "ls", "--sequential-gzip", "--json", "--fields=VS", src)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
			if len(lines) != 2 {
				t.Fatalf("ls: %s", data)
			}
			for n, line := range lines {
				var fields map[string]int
				if err := json.Unmarshal(line, &fields); err != nil {
					t.Fatal(err)
				}
				if off, ok := fields["uncompressedOffset"]; !ok || off != n*len(a) || fields["uncompressedSize"] != len(a) || len(fields) != 2 {
					t.Fatalf("ls: %s", line)
				}
			}
		})
	}
}

func TestSequentialGzipTrailer(t *testing.T) {
	input := append(resourceBytes(1), resourceBytes(2)...)
	bad := tailMember(t, input)
	bad[len(bad)-8] ^= 1
	for _, data := range [][]byte{bad, bad[:len(bad)-8]} {
		src := filepath.Join(t.TempDir(), "bad.warc.gz")
		if err := os.WriteFile(src, data, 0600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"validate"}, {"convert", "warc", "--incomplete-tail=drop"}, {"repair", "--incomplete-tail=salvage"}, {"cat"}, {"ls"}} {
			out := t.TempDir()
			if args[0] == "convert" || args[0] == "repair" {
				args = append(args, "--one-to-one", "--output-dir", out)
			}
			if _, err := commandOutput(t, append(args, "--sequential-gzip", src)...); err == nil {
				t.Fatalf("%v missed gzip error", args)
			}
			if _, err := os.Stat(filepath.Join(out, "bad.warc.gz")); !os.IsNotExist(err) {
				t.Fatalf("%v published corrupt output", args)
			}
		}
	}
}

func TestSequentialGzipSelectionStopsBeforeBadTrailer(t *testing.T) {
	first := resourceBytes(1)
	data := tailMember(t, append(first, resourceBytes(2)...))
	data[len(data)-8] ^= 1
	src := filepath.Join(t.TempDir(), "selection.warc.gz")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"validate", "convert warc", "repair", "cat", "ls"} {
		for _, selection := range []string{"--nth=1", "--limit=1"} {
			args := append(strings.Fields(name), "--sequential-gzip", selection)
			out := t.TempDir()
			switch name {
			case "convert warc", "repair":
				args = append(args, "--one-to-one", "--output-dir", out)
			case "ls":
				args = append(args, "--fields=a")
			}
			got, err := commandOutput(t, append(args, src)...)
			if err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			switch name {
			case "validate":
				continue
			case "convert warc", "repair":
				got, err = commandOutput(t, "ls", "--fields=a", filepath.Join(out, filepath.Base(src)))
			case "cat":
				if !bytes.Equal(got, first) {
					t.Fatalf("%v: unexpected record", args)
				}
				continue
			}
			if err != nil || bytes.Count(got, []byte("example.org/")) != 1 {
				t.Fatalf("%v: %s %v", args, got, err)
			}
		}
	}
}

func TestSequentialGzipScope(t *testing.T) {
	for _, name := range []string{"index", "dedup", "redupe", "audit", "recover", "serve", "convert arc", "convert nedlib"} {
		cmd, _, err := newTestApplication().Root.Find(strings.Fields(name))
		if err != nil || cmd.Flags().Lookup("sequential-gzip") != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := commandOutput(t, "cat", "--sequential-gzip", src); err != nil || !bytes.Equal(data, resourceBytes(1)) {
		t.Fatalf("plain: %v", err)
	}
	for _, name := range []string{"ls", "cat", "convert warc", "repair", "validate"} {
		if err := executeCaptureCommand(t, append(strings.Fields(name), "--sequential-gzip", "--offset=1", src)...); err == nil || !strings.Contains(err.Error(), "nonzero --offset") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
