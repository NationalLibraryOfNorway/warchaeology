// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build largefiles

package cdxstore

import (
	"strings"
	"testing"
)

func TestLargeFilesRestore(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.Upload(t.Context(), strings.NewReader(uploadLine), UploadOptions{}); err != nil {
		t.Fatal(err)
	}
	checkBackupRestore(t, d)
}
