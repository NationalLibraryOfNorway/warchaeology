// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warctest

import (
	"os"
	"path/filepath"
	"testing"
)

// DanglingCollection creates two linked revisits, a backup donor, and original captures.
func DanglingCollection(t *testing.T) (root, backup, originals string) {
	t.Helper()
	root, backup, originals = t.TempDir(), t.TempDir(), t.TempDir()
	date := "2021-01-02T03:04:05Z"
	a := Response(t, "a", date)
	b := Revisit(t, "b", date, a)
	c := Revisit(t, "c", date, b)
	if err := os.Mkdir(filepath.Join(root, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(root, "nested", "b.warc"):   File(t, b),
		filepath.Join(root, "c.warc"):             File(t, c),
		filepath.Join(backup, "lost.warc"):        File(t, a),
		filepath.Join(originals, "original.warc"): File(t, Response(t, "b", date), Response(t, "c", date)),
	}
	for path, src := range files {
		if err := os.Rename(src, path); err != nil {
			t.Fatal(err)
		}
	}
	return root, backup, originals
}
