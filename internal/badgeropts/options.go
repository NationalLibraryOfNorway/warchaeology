// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

// Package badgeropts centralizes the disk-backed Badger defaults.
package badgeropts

import (
	"testing"

	"github.com/dgraph-io/badger/v4"
)

// DefaultOptions bounds the initial WAL and value log mappings in ordinary
// tests. Apply store-specific settings afterwards so they always take precedence.
func DefaultOptions(dir string) badger.Options {
	return defaults(dir, testing.Testing())
}

func defaults(dir string, testBinary bool) badger.Options {
	opts := badger.DefaultOptions(dir)
	if testBinary && !largeFiles {
		// Badger maps twice each configured size, even for an empty database.
		opts = opts.WithMemTableSize(16 << 20).WithValueLogFileSize(16 << 20)
	}
	return opts
}
