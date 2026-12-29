// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	auditcmd "github.com/nationallibraryofnorway/warchaeology/v10/cmd/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/cmdtest"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/recover"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
)

// The fixture contains the response and revisit emitted by b385e3ca dedup --repair.
func TestLegacyChunkRecovery(t *testing.T) {
	f, err := os.Open("testdata/v3-chunked.warc.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, f)
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	split := strings.LastIndex(string(data), "WARC/1.1\r\n")
	original, link := string(data[:split]), string(data[split:])
	const legacy = "e3959d41fc81f8cae9aa6a175c5527fa4f5f5c9a393f5429897a76f2ac19843b"
	const decoded = "6896d9ea3f73a4434f5832bc65714e7d066f177373f36f34dc8a6f735daa41b1"
	for _, mode := range []string{"legacy", "partial", "correct", "unrelated", "damaged", "backup", "backup-mixed", "backup-damaged", "backup-conflict"} {
		t.Run(mode, func(t *testing.T) {
			donor := original
			first := strings.Replace(link, "WARC-Date: 2026", "WARC-Date: 2027", 1)
			switch mode {
			case "partial", "correct":
				donor = strings.Replace(donor, legacy, decoded, 1)
			case "backup-conflict":
				donor = strings.Replace(donor, "https://example.org/1", "https://example.org/other", 1)
			case "damaged", "backup-damaged":
				donor = strings.Replace(donor, "AAAAAAAA", "BAAAAAAA", 1)
			case "unrelated":
				first = strings.Replace(first, legacy, strings.Repeat("0", 64), 1)
			}
			if mode == "correct" {
				first = strings.Replace(first, legacy, decoded, 1)
			}
			chain := strings.NewReplacer("000000000002>", "000000000003>", "000000000001>", "000000000002>", "https://example.org/2", "https://example.org/3", "https://example.org/1", "https://example.org/2", "WARC-Refers-To-Date: 2026-01-01", "WARC-Refers-To-Date: 2027-01-02").Replace(first)
			if mode == "backup-mixed" {
				chain = strings.Replace(chain, legacy, decoded, 1)
			}
			sibling := strings.ReplaceAll(first, "000000000002>", "000000000004>")
			root := t.TempDir()
			for name, contents := range map[string]string{"a": donor, "b": first, "c": chain, "d": sibling} {
				if err := os.WriteFile(filepath.Join(root, name+".warc"), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var backups []string
			if strings.HasPrefix(mode, "backup") {
				dir := t.TempDir()
				if err := os.Rename(filepath.Join(root, "a.warc"), filepath.Join(dir, "a.warc")); err != nil {
					t.Fatal(err)
				}
				backups = []string{dir}
			}
			strict := testOptions(t, root)
			strict.Audit = true
			strict.VerifyPayloads = true
			if err := strict.Run(t.Context()); (err == nil) != (mode == "correct") {
				t.Fatalf("initial verification: %v", err)
			}
			dst := filepath.Join(t.TempDir(), "fixed")
			var report bytes.Buffer
			args := []string{root, "--output-dir", dst}
			for _, backup := range backups {
				args = append(args, "--recovery-source", backup)
			}
			err := cmdtest.Run(t, recover.NewCmdRecover(), &report, args...)
			if mode == "unrelated" || mode == "damaged" || mode == "backup-damaged" || mode == "backup-conflict" {
				if err == nil {
					t.Fatal("published damaged collection")
				}
				if _, err := os.Stat(dst); !os.IsNotExist(err) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v %s", err, report.String())
			}
			if len(backups) > 0 {
				if err := os.Remove(filepath.Join(backups[0], "a.warc")); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(report.String(), `"restored-donor":1`) {
					t.Fatal(report.String())
				}
			}
			// Replay the direct and second-generation revisits from staging output.
			collection, err := audit.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := collection.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := collection.Scan(t.Context(), dst); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"000000000002", "000000000003"} {
				entry, err := collection.Inventory.ByID(t.Context(), "urn:uuid:20add669-b781-4c66-977c-"+id)
				if err != nil || entry == nil {
					t.Fatalf("lookup: %v", err)
				}
				record, err := collection.Inventory.Reconstruct(t.Context(), entry)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := record.Close(); err != nil {
						t.Error(err)
					}
				})
				block := record.Block().(gowarc.HttpResponseBlock)
				body, err := block.PayloadBytes()
				if err != nil {
					t.Fatal(err)
				}
				entity, err := io.ReadAll(body)
				if err != nil || string(entity) != strings.Repeat("A", 4096) || string(block.ProtocolHeaderBytes()) != "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" {
					t.Fatalf("replayed capture changed: %v", err)
				}
			}
			for _, verify := range []bool{false, true} {
				o := testOptions(t, dst)
				o.Audit = true
				o.VerifyPayloads = verify
				if err := o.Run(t.Context()); err != nil {
					t.Fatal(err)
				}
				wantExpansion := int64(0)
				if verify {
					wantExpansion = 4096
				}
				if y := o.report.Periods["2027"]; y == nil || y.Expansion != wantExpansion {
					t.Fatalf("decoded expansion: %+v", y)
				}
			}
		})
	}
}

func TestAuditResourceRevisitFraming(t *testing.T) {
	const mime = "application/http; msgtype=response"
	body := strings.Repeat("hello", 500)
	message := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	httpDonor := warctest.Resource(t, "first", mime, message)
	plainDonor := warctest.Resource(t, "plain", "text/plain", body)
	httpCapture := warctest.Resource(t, "second", mime, message)
	plainCapture := warctest.Resource(t, "third", "text/plain", body)
	for _, tc := range []struct {
		name           string
		donor, capture gowarc.WarcRecord
	}{
		{"http-to-http", httpDonor, httpCapture},
		{"http-to-plain", httpDonor, plainCapture},
		{"plain-to-http", plainDonor, httpCapture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOptions(t, warctest.File(t, tc.donor, tc.capture))
			if err := o.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if year := o.report.Periods["2022"]; year == nil || !year.Completed || year.Revisits != 1 {
				t.Fatalf("expected one published revisit: %+v", year)
			}
			var report bytes.Buffer
			if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, o.OutputDir, "--verify-payloads"); err != nil || !strings.Contains(report.String(), "output-consistent") {
				t.Fatalf("audit: %v %s", err, &report)
			}
		})
	}
}
