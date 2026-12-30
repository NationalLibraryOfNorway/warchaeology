// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit_test

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
)

func TestExamineAfterSourcesGoOffline(t *testing.T) {
	const date = "2021-01-02T03:04:05Z"
	donor := warctest.Response(t, "donor", date)
	link := warctest.Revisit(t, "later", date, donor)
	parent := t.TempDir()
	root := filepath.Join(parent, "collection")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	// The revisit is scanned before the file containing its donor.
	if err := os.Rename(warctest.File(t, link), filepath.Join(root, "a.warc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(warctest.File(t, donor), filepath.Join(root, "b.warc")); err != nil {
		t.Fatal(err)
	}

	run, err := audit.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testcheck.Close(t, run) })
	if err := run.Scan(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(parent, "offline")); err != nil {
		t.Fatal(err)
	}
	if err := run.Examine(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run.WriteReport(&out); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Summary audit.Summary   `json:"summary"`
		Records []audit.Finding `json:"records"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Summary.Complete || report.Summary.Files != 2 || report.Summary.Revisits != 1 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if len(report.Records) != 1 || report.Records[0].Status != "output-consistent" || report.Records[0].ID != link.RecordId() {
		t.Fatalf("unexpected audit report: %s", out.Bytes())
	}
}
