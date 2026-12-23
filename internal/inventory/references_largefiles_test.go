// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build largefiles

package inventory

import "testing"

func TestLargeFilesReferenceIndexSize(t *testing.T) {
	if n := openReferenceBytes(t); n < 2<<30 {
		t.Fatalf("expected production mappings, got %d bytes", n)
	}
}
