// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build largefiles

package index

import (
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestLargeFilesReopenFileIndex(t *testing.T) {
	dir := t.TempDir()
	idx, err := NewFileIndex(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	result := stat.NewResult("input.warc")
	result.IncrRecords()
	err = idx.SaveFileStats("input.warc", result)
	testcheck.Close(t, idx)
	if err != nil {
		t.Fatal(err)
	}

	reopened, err := NewFileIndex(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reopened)
	got, err := reopened.GetFileStats("input.warc")
	if err != nil || got == nil || got.Records() != 1 {
		t.Fatalf("reopened stats: %v, %v", got, err)
	}
}

func TestLargeFilesReopenDigestIndex(t *testing.T) {
	dir := t.TempDir()
	idx, err := NewDigestIndex(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	ref := &gowarc.RevisitRef{TargetRecordId: "<urn:uuid:ce151eae-2bb0-41a7-a1b5-a984d5e4fa70>", TargetDate: "2006-11-17T11:48:47Z"}
	first, err := idx.ClaimDonor("key", ref)
	testcheck.Close(t, idx)
	if err != nil || first != nil {
		t.Fatalf("first claim: %v, %v", first, err)
	}

	reopened, err := NewDigestIndex(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reopened)
	got, err := reopened.ClaimDonor("key", &gowarc.RevisitRef{TargetDate: ref.TargetDate})
	if err != nil || got == nil || got.TargetRecordId != ref.TargetRecordId {
		t.Fatalf("reopened donor: %v, %v", got, err)
	}
}
