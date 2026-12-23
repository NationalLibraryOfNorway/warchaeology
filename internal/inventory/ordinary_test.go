// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build !largefiles

package inventory

import "testing"

func TestOrdinaryReferenceIndexSize(t *testing.T) {
	if n := openReferenceBytes(t); n <= 0 || n >= 256<<20 {
		t.Fatalf("unexpected scratch size: %d bytes", n)
	}
}
