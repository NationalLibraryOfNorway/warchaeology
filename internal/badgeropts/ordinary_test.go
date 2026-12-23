// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build !largefiles

package badgeropts

import (
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func TestOrdinaryDefaults(t *testing.T) {
	want := badger.DefaultOptions("dir").WithMemTableSize(16 << 20).WithValueLogFileSize(16 << 20)
	checkOptions(t, DefaultOptions("dir"), want)
}
