// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v8/internal/testcheck"
)

func openReferenceBytes(t *testing.T) int64 {
	t.Helper()
	idx, err := OpenReferenceIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)
	// Close truncates the preallocated files.
	n := idx.FileBytes()
	t.Logf("open scratch database: %d bytes", n)
	return n
}
