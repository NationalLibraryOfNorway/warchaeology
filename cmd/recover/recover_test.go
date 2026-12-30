// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package recover_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	auditcmd "github.com/nationallibraryofnorway/warchaeology/v10/cmd/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/cmdtest"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/recover"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
	"github.com/spf13/viper"
)

func TestCollectionRecovery(t *testing.T) {
	for _, mode := range []string{"backup", "original", "unavailable", "conflicting-backup"} {
		t.Run(mode, func(t *testing.T) {
			root, backup, originals := warctest.DanglingCollection(t)
			before, err := os.ReadFile(filepath.Join(root, "nested", "b.warc"))
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "recovered")
			var backups []string
			if mode == "backup" || mode == "conflicting-backup" {

				backups = []string{backup}
				if mode == "conflicting-backup" {
					dup := warctest.Response(t, "a", "2022-01-02T03:04:05Z")
					if err := os.Rename(warctest.File(t, dup), filepath.Join(backup, "conflict.warc")); err != nil {
						t.Fatal(err)
					}
				}
			}

			var out bytes.Buffer
			cmd := recover.NewCmdRecover()
			args := []string{root, "--output-dir", dst}
			if mode == "original" {
				cmd = auditcmd.NewCmdAudit()
				args = []string{root, "--repair-to", dst, "--originals", originals}
			}
			for _, p := range backups {
				args = append(args, "--recovery-source", p)
			}
			var warnings bytes.Buffer
			cmd.SetErr(&warnings)
			cmd.SetOut(&out)
			cmd.SetArgs(args)
			err = cmd.Execute()
			if mode == "original" && !strings.Contains(warnings.String(), "deprecated: audit --repair-to; use warc recover --output-dir") {
				t.Fatalf("missing deprecation warning: %s", &warnings)
			}
			if mode == "unavailable" || mode == "conflicting-backup" {
				if err == nil {
					t.Fatal("unverified recovery published")
				}
				if _, e := os.Stat(dst); !os.IsNotExist(e) {
					t.Fatal(e)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v %s", err, out.String())
			}
			after, err := os.ReadFile(filepath.Join(root, "nested", "b.warc"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("source changed", err)
			}
			if err := os.Rename(backup, backup+".offline"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(originals, originals+".offline"); err != nil {
				t.Fatal(err)
			}
			if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, dst); err != nil {
				t.Fatal(err)
			}
			if mode == "backup" {
				copied, err := os.ReadFile(filepath.Join(dst, "nested", "b.warc"))
				if err != nil || !bytes.Equal(before, copied) {
					t.Fatal("unaffected file changed", err)
				}
			}
		})
	}
}

func TestRecoveryCandidateIsNeverSubstituted(t *testing.T) {
	root, _, _ := warctest.DanglingCollection(t)
	copy := warctest.Response(t, "unrelated", "2020-01-02T03:04:05Z")
	if err := os.Rename(warctest.File(t, copy), filepath.Join(root, "copy.warc")); err != nil {
		t.Fatal(err)
	}
	for _, verify := range []bool{false, true} {
		t.Run(fmt.Sprintf("verify=%t", verify), func(t *testing.T) {
			var out bytes.Buffer
			dst := filepath.Join(t.TempDir(), "fixed")
			args := []string{root, "--output-dir", dst}
			if verify {
				args = append(args, "--verify-payloads")
			}
			if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, args...); err == nil {
				t.Fatal("digest-only repair accepted")
			}
			if _, err := os.Stat(dst); !os.IsNotExist(err) {
				t.Fatalf("destination stat: %v", err)
			}
			var report struct {
				Summary audit.Summary `json:"summary"`
			}
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			want := 0
			if verify {
				want = 1
			}
			if report.Summary.Counts["digest-only-candidate"] != want || report.Summary.Verified.Missing != 1 {
				t.Fatal(out.String())
			}
		})
	}
}

func TestRecoveryCopiesUntouchedExtents(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "lost", date)
	revisit := warctest.Revisit(t, "replace", date, donor)
	original := warctest.Response(t, "replace", date)
	first := warctest.Resource(t, "first", "text/plain", "before")
	last := warctest.Resource(t, "last", "text/plain", "after")
	readRecord := func(record gowarc.WarcRecord) []byte {
		t.Helper()
		data, err := os.ReadFile(warctest.File(t, record))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	originals := filepath.Dir(warctest.File(t, original))
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%t", compressed), func(t *testing.T) {
			filename := "mixed.warc"
			encode := func(data []byte) []byte { return data }
			if compressed {
				filename += ".gz"
				encode = func(data []byte) []byte {
					var b bytes.Buffer
					w := gzip.NewWriter(&b)
					w.Name = "original member"
					if _, err := w.Write(data); err != nil {
						t.Fatal(err)
					}
					testcheck.Close(t, w)
					return b.Bytes()
				}
			}
			prefix, suffix := encode(readRecord(first)), encode(readRecord(last))
			data := bytes.Join([][]byte{prefix, encode(readRecord(revisit)), suffix}, nil)
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, filename), data, 0600); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "fixed")
			var out bytes.Buffer
			if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dst, "--originals", originals); err != nil {
				t.Fatal(err, out.String())
			}
			got, err := os.ReadFile(filepath.Join(dst, filename))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(got, prefix) || !bytes.HasSuffix(got, suffix) || bytes.Equal(got, data) {
				t.Fatal("expected only the middle record extent to change")
			}
			offset := int64(len(prefix))
			rd, err := gowarc.Open(filepath.Join(dst, filename), gowarc.ReaderConfig{Offset: offset})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, rd)
			rec, err := rd.Next()
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, rec)
			want := gowarc.Position{Space: gowarc.Physical, Offset: offset, Size: int64(len(got) - len(prefix) - len(suffix))}
			if rec.Position != want || rec.WarcRecord.Type() != gowarc.Response || rec.WarcRecord.RecordId() != original.RecordId() {
				t.Fatalf("unexpected rewritten record %s at %+v, want %+v", rec.WarcRecord.RecordId(), rec.Position, want)
			}
		})
	}
}

func TestRecoveryRechecksRevisitsAffectedByReplacement(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	middle := warctest.Revisit(t, "middle", date, donor)
	child := warctest.Revisit(t, "child", date, middle)
	otherPayload := strings.Repeat("z", len(warctest.Payload))
	original := warctest.ResponseWithPayload(t, "middle", date, otherPayload)
	root := filepath.Dir(warctest.File(t, donor, middle, child))
	originals := filepath.Dir(warctest.File(t, original))
	dst := filepath.Join(t.TempDir(), "fixed")
	var out bytes.Buffer
	err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dst, "--originals", originals)
	if err == nil || !strings.Contains(out.String(), "after-recovery-digest-mismatch") {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("destination stat: %v", err)
	}
}

func TestRecoveryReportsIncompleteCoverageBeforeStaging(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	revisit := warctest.Revisit(t, "revisit", date, donor)
	data, err := os.ReadFile(warctest.File(t, donor))
	if err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	w := gzip.NewWriter(&encoded)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	testcheck.Close(t, w)
	// Add a second member whose CRC trailer is corrupt. The scanner has
	// already indexed the first, valid donor when it encounters the error.
	bad := bytes.Clone(encoded.Bytes())
	bad[len(bad)-8] ^= 1
	root := filepath.Dir(warctest.File(t, revisit))
	payload := append(bytes.Clone(encoded.Bytes()), bad...)
	if err := os.WriteFile(filepath.Join(root, "partial.warc.gz"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "fixed")
	var out bytes.Buffer
	err = cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dst)
	if err == nil || !strings.Contains(out.String(), `"scanComplete":false`) || !strings.Contains(out.String(), `"status":"unreadable"`) {
		t.Fatal(err, out.String())
	}
	staged, err := os.ReadDir(filepath.Dir(dst))
	if err != nil || len(staged) != 0 {
		t.Fatal("incomplete scan staged output", err)
	}
}

func TestRecoveryRejectsCorruptExactBackup(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	revisit := warctest.Revisit(t, "revisit", date, donor)
	bad := warctest.ResponseWithPayload(t, "donor", date, strings.Repeat("z", len(warctest.Payload)))
	bad.WarcHeader().Set(gowarc.WarcPayloadDigest, donor.WarcHeader().Get(gowarc.WarcPayloadDigest))
	root := filepath.Dir(warctest.File(t, revisit))
	backup := filepath.Dir(warctest.File(t, bad))
	dst := filepath.Join(t.TempDir(), "fixed")
	var out bytes.Buffer
	err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dst, "--recovery-source", backup)
	if err == nil || !strings.Contains(out.String(), "after-recovery-directly-dangling") {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("destination stat: %v", err)
	}
}

func TestExactURIDateRecovery(t *testing.T) {
	date := "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	rv := warctest.Revisit(t, "later", date, donor)
	rv.WarcHeader().Delete(gowarc.WarcRefersTo)
	root := filepath.Dir(warctest.File(t, rv))
	backup := filepath.Dir(warctest.File(t, donor))
	var out bytes.Buffer
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", filepath.Join(t.TempDir(), "fixed"), "--recovery-source", backup); err != nil {
		t.Fatal(err, out.String())
	}
}

func TestRecoveryMaterializesBackupWithDifferentDigestLabel(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	donor.WarcHeader().Set(gowarc.WarcPayloadDigest, fmt.Sprintf("sha1:%x", sha1.Sum([]byte(warctest.Payload))))
	revisit := warctest.Revisit(t, "later", date, donor)
	revisit.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+inventory.HashString(warctest.Payload))
	root := filepath.Dir(warctest.File(t, revisit))
	backup := filepath.Dir(warctest.File(t, donor))
	dst := filepath.Join(t.TempDir(), "fixed")
	var out bytes.Buffer
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dst, "--recovery-source", backup); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), `"restored-from-donor":1`) {
		t.Fatal(out.String())
	}
	out.Reset()
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, dst, "--verify-payloads"); err != nil {
		t.Fatal(err, out.String())
	}
}

func TestLegacyChunkedRequestResourceRecovery(t *testing.T) {
	const header = "POST /submit HTTP/1.1\r\nHost: example.org\r\nTransfer-Encoding: chunked\r\n\r\n"
	const stored = "2\r\nhe\r\n3\r\nllo\r\n0\r\n\r\n"
	const mime = "application/http; msgtype=request"
	donor := warctest.Resource(t, "donor", mime, header+stored)
	capture := warctest.Resource(t, "later", mime, header+stored)
	ref, err := donor.CreateRevisitRef(gowarc.ProfileIdenticalPayloadDigestV1_1)
	if err != nil {
		t.Fatal(err)
	}
	link, err := capture.ToRevisitRecord(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, link)
	for _, record := range []gowarc.WarcRecord{donor, link} {
		record.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+inventory.HashString(stored))
	}
	input := warctest.File(t, donor, link)
	root := filepath.Dir(input)
	var report bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, root, "--verify-payloads"); err == nil || !strings.Contains(report.String(), `"legacy-chunked-digest":2`) {
		t.Fatalf("audit returned %v: %s", err, &report)
	}
	dst := filepath.Join(t.TempDir(), "recovered")
	report.Reset()
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &report, root, "--output-dir", dst); err != nil {
		t.Fatalf("recovery returned %v: %s", err, &report)
	}
	data, err := os.ReadFile(filepath.Join(dst, filepath.Base(input)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(header+stored)) || bytes.Count(data, []byte("WARC-Payload-Digest: sha256:"+inventory.HashString("hello")+"\r\n")) != 2 {
		t.Fatal("expected original request framing and corrected entity labels on both records")
	}
	report.Reset()
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, dst, "--verify-payloads"); err != nil || !strings.Contains(report.String(), `"output-consistent":1`) {
		t.Fatalf("recovered audit returned %v: %s", err, &report)
	}
}

func TestRecoverRequiresOutputDirectory(t *testing.T) {
	var report bytes.Buffer
	err := cmdtest.Run(t, recover.NewCmdRecover(), &report, t.TempDir())
	if err == nil || err.Error() != "recover requires --output-dir" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRecoverFlagsOverrideConfig(t *testing.T) {
	t.Cleanup(viper.Reset)
	root, backup, _ := warctest.DanglingCollection(t)
	configured := filepath.Join(t.TempDir(), "configured")
	destination := filepath.Join(t.TempDir(), "requested")
	viper.SetConfigType("yaml")
	config := fmt.Sprintf("output-dir: %q\nrecovery-source:\n  - %q\n", configured, filepath.Join(t.TempDir(), "missing"))
	if err := viper.ReadConfig(strings.NewReader(config)); err != nil {
		t.Fatal(err)
	}

	var report bytes.Buffer
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &report, root, "--output-dir", destination, "--recovery-source", backup); err != nil {
		t.Fatalf("recover: %v\n%s", err, &report)
	}
	if _, err := os.Stat(filepath.Join(destination, "nested", "b.warc")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(configured); !os.IsNotExist(err) {
		t.Fatalf("configured destination: %v", err)
	}
}
