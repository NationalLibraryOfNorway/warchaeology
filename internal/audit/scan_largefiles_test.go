// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build largefiles

package audit_test

import (
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
)

func TestLargeFilesReopenAuditInventory(t *testing.T) {
	dir := t.TempDir()
	record := warctest.Response(t, "donor", "2021-01-02T03:04:05Z")
	path := warctest.File(t, record)
	run, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = run.Scan(t.Context(), path)
	testcheck.Close(t, run)
	if err != nil {
		t.Fatal(err)
	}

	reopened, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reopened)
	got, err := reopened.Inventory.ByID(t.Context(), record.RecordId())
	if err != nil || got == nil {
		t.Fatalf("reopened audit entry: %v, %v", got, err)
	}
}
