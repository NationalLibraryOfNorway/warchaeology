// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit_test

import (
	"bytes"
	"compress/gzip"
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
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestCollectionAudit(t *testing.T) {
	root, backup, originals := warctest.DanglingCollection(t)
	var out bytes.Buffer
	execute := func() error {
		cmd := auditcmd.NewCmdAudit()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{root, "--originals", originals})
		return cmd.Execute()
	}
	if err := execute(); err == nil {
		t.Fatal("missing donor passed")
	}
	var report struct {
		Summary audit.Summary   `json:"summary"`
		Records []audit.Finding `json:"records"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Missing != 1 || report.Summary.Counts["directly-dangling"] != 1 || report.Summary.Counts["transitively-dangling"] != 1 {
		t.Fatalf("%+v", report)
	}
	if err := os.Rename(filepath.Join(backup, "lost.warc"), filepath.Join(root, "lost.warc")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := execute(); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Summary.Counts["original-verified"] != 2 {
		t.Fatalf("%v %s", err, out.String())
	}
}

func TestAuditStaleOriginal(t *testing.T) {
	date := "2021-01-02T03:04:05Z"
	donor := warctest.Response(t, "donor", date)
	lost := warctest.ResponseWithPayload(t, "revisit", date, "different original body")
	lost.WarcHeader().Set(gowarc.WarcPayloadDigest, donor.WarcHeader().Get(gowarc.WarcPayloadDigest))
	rv := warctest.Revisit(t, "revisit", date, donor)
	source := filepath.Dir(warctest.File(t, donor, rv))
	originals := filepath.Dir(warctest.File(t, lost))
	var out bytes.Buffer
	check := func(cmd *cobra.Command, expected string, success bool, args ...string) {
		t.Helper()
		out.Reset()
		err := cmdtest.Run(t, cmd, &out, append([]string{source}, args...)...)
		if (err == nil) != success || !strings.Contains(out.String(), expected) {
			t.Fatalf("%v %s", err, &out)
		}
	}
	check(auditcmd.NewCmdAudit(), "output-consistent", true, "--verify-payloads")
	check(auditcmd.NewCmdAudit(), "original-mismatch", false, "--originals", originals)
	check(recover.NewCmdRecover(), "restored-original-corrected-digest", true, "--originals", originals, "--output-dir", filepath.Join(t.TempDir(), "fixed"))
}

func TestAuditDisambiguatesRevisitDonorByPayload(t *testing.T) {
	const date = "2021-01-02T03:04:05Z"
	donor := warctest.Response(t, "donor", date)
	other := warctest.ResponseWithPayload(t, "other", date, strings.Repeat("x", len(warctest.Payload)))
	other.WarcHeader().Set(gowarc.WarcTargetURI, donor.WarcHeader().Get(gowarc.WarcTargetURI))
	link := warctest.Revisit(t, "revisit", "2021-01-03T03:04:05Z", donor)
	link.WarcHeader().Delete(gowarc.WarcRefersTo)
	root := filepath.Dir(warctest.File(t, other, donor, link))
	var report bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, root, "--verify-payloads"); err != nil || !strings.Contains(report.String(), "output-consistent") {
		t.Fatalf("audit returned %v: %s", err, &report)
	}
}

func TestAuditIncomplete(t *testing.T) {
	root, _, _ := warctest.DanglingCollection(t)
	if err := os.WriteFile(filepath.Join(root, "bad.warc.gz"), []byte{31, 139, 8, 0}, 0644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root); err == nil {
		t.Fatal("incomplete audit passed")
	}
	var r struct {
		Summary audit.Summary `json:"summary"`
	}
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.Summary.Complete || r.Summary.Counts["unreadable"] != 1 || r.Summary.Revisits != 2 {
		t.Fatal(out.String())
	}
}

func TestAuditUnparseableResponse(t *testing.T) {
	root := t.TempDir()
	const body = "HTTP/1.1 invalid\r\n\r\nbody"
	const id = "urn:uuid:20add669-b781-4c66-977c-000000000001"
	record := fmt.Sprintf("WARC/1.1\r\nWARC-Type: response\r\nWARC-Date: 2021-01-02T03:04:05Z\r\nWARC-Record-ID: <%s>\r\nWARC-Target-URI: https://example.org/\r\nContent-Type: application/http; msgtype=response\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", id, len(body), body)
	prefix, err := os.ReadFile(warctest.File(t, warctest.Response(t, "first", "2021-01-02T03:04:05Z")))
	if err != nil {
		t.Fatal(err)
	}
	const revisitID = "urn:uuid:20add669-b781-4c66-977c-000000000002"
	link := fmt.Sprintf("WARC/1.1\r\nWARC-Type: revisit\r\nWARC-Date: 2021-01-03T03:04:05Z\r\nWARC-Record-ID: <%s>\r\nWARC-Refers-To: <%s>\r\nWARC-Target-URI: https://example.org/\r\nWARC-Profile: %s\r\nContent-Length: 0\r\n\r\n\r\n\r\n", revisitID, id, gowarc.ProfileIdenticalPayloadDigestV1_1)
	if err := os.WriteFile(filepath.Join(root, "a.warc"), append(prefix, record+link...), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "report.json")
	cmd := auditcmd.NewCmdAudit()
	cmd.SetArgs([]string{"--report", path, root, "--verify-payloads"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("incomplete audit passed")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Summary audit.Summary   `json:"summary"`
		Records []audit.Finding `json:"records"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Summary.Complete || report.Summary.Missing != 0 || report.Summary.Revisits != 1 || len(report.Records) != 2 {
		t.Fatal(string(data))
	}
	for _, finding := range report.Records {
		if finding.File != "a.warc" || !strings.Contains(finding.Detail, inventory.UnparsedHTTPHeaders) {
			t.Fatal(finding)
		}
		switch finding.ID {
		case id:
			if finding.Status != "invalid-record" || finding.Offset != int64(len(prefix)) {
				t.Fatal(finding)
			}
		case revisitID:
			if finding.Status != "unverifiable" || !strings.Contains(finding.Detail, id) {
				t.Fatal(finding)
			}
		default:
			t.Fatal(finding)
		}
	}
	if report.Summary.Counts["invalid-record"] != 1 || report.Summary.Counts["unverifiable"] != 1 {
		t.Fatal(report.Summary)
	}
}

func TestAuditMalformedRevisitDate(t *testing.T) {
	const date = "2023-01-02T03:04:05Z"
	donor := warctest.Response(t, "a", date)
	link := warctest.Revisit(t, "b", date, donor)
	link.WarcHeader().Set(gowarc.WarcRefersToDate, "invalid")
	src := warctest.File(t, donor, link)
	var out bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, filepath.Dir(src)); err == nil {
		t.Fatal("certified invalid revisit")
	}
	var report struct {
		Summary audit.Summary   `json:"summary"`
		Records []audit.Finding `json:"records"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Summary.Complete || report.Summary.Counts["unverifiable"] != 1 || len(report.Records) != 1 || report.Records[0].Detail != "invalid revisit target date" {
		t.Fatalf("%s", out.Bytes())
	}
}

func TestAuditResponseRevisitLength(t *testing.T) {
	const date = "2021-01-02T03:04:05Z"
	donor := warctest.ResponseWithPayload(t, "donor", date, strings.Repeat("A", 4096))
	shorter := warctest.ResponseWithPayload(t, "short", date, strings.Repeat("A", 4095))
	ref, err := donor.CreateRevisitRef(gowarc.ProfileIdenticalPayloadDigestV1_1)
	if err != nil {
		t.Fatal(err)
	}
	link, err := shorter.ToRevisitRecord(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, link)
	link.WarcHeader().Set(gowarc.WarcPayloadDigest, donor.WarcHeader().Get(gowarc.WarcPayloadDigest))
	root := filepath.Dir(warctest.File(t, donor, link))
	dst := filepath.Join(t.TempDir(), "recovered")
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{auditcmd.NewCmdAudit(), []string{root, "--verify-payloads"}},
		{recover.NewCmdRecover(), []string{root, "--output-dir", dst}},
	} {
		var report bytes.Buffer
		if err := cmdtest.Run(t, tc.cmd, &report, tc.args...); err == nil || !strings.Contains(report.String(), "response revisit expects 4095 payload bytes, donor supplied 4096") {
			t.Fatalf("audit returned %v: %s", err, &report)
		}
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("recovery destination: %v", err)
	}
}

func TestAuditRecoverySourceRequiresRepairTo(t *testing.T) {
	var report bytes.Buffer
	err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, t.TempDir(), "--recovery-source", t.TempDir())
	if err == nil || err.Error() != "--recovery-source requires --repair-to" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConfiguredRepairTo(t *testing.T) {
	t.Cleanup(viper.Reset)
	root, _, originals := warctest.DanglingCollection(t)
	destination := filepath.Join(t.TempDir(), "recovered")
	viper.SetConfigType("yaml")
	config := fmt.Sprintf("repair-to: %q\noriginals: %q\n", destination, originals)
	if err := viper.ReadConfig(strings.NewReader(config)); err != nil {
		t.Fatal(err)
	}

	var report, warnings bytes.Buffer
	cmd := auditcmd.NewCmdAudit()
	cmd.SetOut(&report)
	cmd.SetErr(&warnings)
	cmd.SetArgs([]string{root})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("repair: %v\n%s", err, &report)
	}
	if !strings.Contains(warnings.String(), "deprecated: audit --repair-to") {
		t.Fatalf("missing warning: %s", &warnings)
	}
	if _, err := os.Stat(filepath.Join(destination, "nested", "b.warc")); err != nil {
		t.Fatal(err)
	}

	// An explicitly empty flag overrides the configured destination and runs a plain audit.
	report.Reset()
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, root, "--repair-to="); err == nil || !strings.Contains(report.String(), "directly-dangling") {
		t.Fatalf("audit: %v\n%s", err, &report)
	}
}

func TestRecoverFullVerificationChecksUnreferencedPayloads(t *testing.T) {
	r := warctest.Resource(t, "bad", "text/plain", "hello")
	r.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	root := filepath.Dir(warctest.File(t, r))
	dest := filepath.Join(t.TempDir(), "published")
	var out bytes.Buffer
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dest, "--verify-payloads"); err == nil || !strings.Contains(out.String(), "invalid-record") {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("destination stat: %v", err)
	}

	out.Reset()
	if err := cmdtest.Run(t, recover.NewCmdRecover(), &out, root, "--output-dir", dest); err != nil {
		t.Fatal(err, out.String())
	}
}

func TestAuditWideURLTarget(t *testing.T) {
	donor := warctest.Response(t, "donor", "2020-01-01T00:00:00Z")
	donor.WarcHeader().Set(gowarc.WarcTargetURI, "https://example.org/"+strings.Repeat("a", 66000))
	link := warctest.Revisit(t, "link", "2021-01-01T00:00:00Z", donor)
	link.WarcHeader().Delete(gowarc.WarcRefersTo)
	root := filepath.Dir(warctest.File(t, donor, link))
	var out bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root); err != nil || !strings.Contains(out.String(), "reference-resolved") {
		t.Fatal(err, out.String())
	}
}

func TestExactURIDateIgnoresRequest(t *testing.T) {
	const date = "2022-09-11T12:00:00Z"
	donor := warctest.Response(t, "donor", date)
	revisit := warctest.Revisit(t, "later", "2022-09-12T12:00:00Z", donor)
	revisit.WarcHeader().Delete(gowarc.WarcRefersTo)
	req := gowarc.NewRecordBuilder(gowarc.Request, gowarc.WithAddMissingDigest(true))
	req.AddWarcHeader(gowarc.WarcRecordID, "<urn:uuid:request>")
	req.AddWarcHeader(gowarc.WarcDate, date)
	req.AddWarcHeader(gowarc.WarcTargetURI, donor.WarcHeader().Get(gowarc.WarcTargetURI))
	req.AddWarcHeader(gowarc.ContentType, "application/http; msgtype=request")
	if _, err := req.WriteString("GET /donor HTTP/1.1\r\nHost: example.org\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	request, _, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = request.Close() })
	for _, records := range [][]gowarc.WarcRecord{{donor, revisit}, {request, donor, revisit}} {
		var report bytes.Buffer
		dir := filepath.Dir(warctest.File(t, records...))
		if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, dir); err != nil {
			t.Fatalf("audit with %d records: %v\n%s", len(records), err, report.String())
		}
	}
}

func TestReferenceAuditAcrossFiles(t *testing.T) {
	const date = "2023-01-02T03:04:05Z"
	root, backup, _ := warctest.DanglingCollection(t)
	donor := warctest.Response(t, "late-donor", date)
	revisit := warctest.Revisit(t, "early-revisit", date, donor)
	for name, record := range map[string]gowarc.WarcRecord{"000.warc": revisit, "zzz.warc": donor} {
		if err := os.Rename(warctest.File(t, record), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, workers := range []string{"1", "4"} {
		var out bytes.Buffer
		if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root, "--concurrency", workers); err == nil {
			t.Fatal("missing donor passed")
		}
		var report struct {
			Summary audit.Summary   `json:"summary"`
			Records []audit.Finding `json:"records"`
		}
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err, out.String())
		}
		s := report.Summary
		if s.Mode != "references" || !s.Complete || s.Missing != 1 || s.Revisits != 3 ||
			s.Counts["reference-resolved"] != 1 || s.Counts["directly-dangling"] != 1 ||
			s.Counts["transitively-dangling"] != 1 || len(report.Records) != 2 {
			t.Fatal(out.String())
		}
	}
	if err := os.Rename(filepath.Join(backup, "lost.warc"), filepath.Join(root, "last.warc")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root); err != nil ||
		!strings.Contains(out.String(), `"reference-resolved":3`) {
		t.Fatal(err, out.String())
	}
}

func TestReferenceAuditConflictsAndCycles(t *testing.T) {
	const date = "2023-01-02T03:04:05Z"
	donor := warctest.Response(t, "donor", date)
	conflict := warctest.Response(t, "donor", "2023-02-02T03:04:05Z")
	link := warctest.Revisit(t, "link", date, donor)
	cycle := warctest.Revisit(t, "cycle", date, donor)
	cycle.WarcHeader().Set(gowarc.WarcRefersTo, "<"+cycle.RecordId()+">")
	cycle.WarcHeader().Delete(gowarc.WarcRefersToTargetURI)
	cycle.WarcHeader().Delete(gowarc.WarcRefersToDate)
	root := filepath.Dir(warctest.File(t, donor, conflict, link, cycle))
	var out bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root); err == nil {
		t.Fatal("invalid references passed")
	}
	for _, detail := range []string{"conflicting-id", "ambiguous revisit target", "revisit reference cycle"} {
		if !strings.Contains(out.String(), detail) {
			t.Fatalf("missing %q in %s", detail, &out)
		}
	}
}

func TestReferenceAuditGzipCoverage(t *testing.T) {
	donor := warctest.Response(t, "donor", "2023-01-02T03:04:05Z")
	source, err := os.ReadFile(warctest.File(t, donor))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		payload []byte
		badCRC  bool
	}{
		{name: "valid", payload: source},
		{name: "short block", payload: source[:len(source)-100]},
		{name: "bad CRC", payload: source, badCRC: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var member bytes.Buffer
			writer := gzip.NewWriter(&member)
			if _, err := writer.Write(test.payload); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			raw := member.Bytes()
			if test.badCRC {
				raw[len(raw)-8] ^= 1
			}
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "input.warc.gz"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &out, root)
			wantComplete := test.name == "valid"
			var report struct {
				Summary audit.Summary `json:"summary"`
			}
			if parseErr := json.Unmarshal(out.Bytes(), &report); parseErr != nil ||
				report.Summary.Complete != wantComplete || (err == nil) != wantComplete {
				t.Fatal(err, parseErr, out.String())
			}
		})
	}
}
