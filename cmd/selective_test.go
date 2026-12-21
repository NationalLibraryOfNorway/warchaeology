// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func syntheticFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.warc")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func TestLegacyValidationCheckpointIsolation(t *testing.T) {
	raw, _ := syntheticChunked("1.1", 1, "legacy")
	args := []string{"validate", "--keep-index", "--index-dir", t.TempDir(), syntheticFile(t, raw)}
	for _, legacy := range []bool{true, false, true, false} {
		err := executeCaptureCommand(t, append(args, fmt.Sprintf("--legacy-chunked-digest=%t", legacy))...)
		if (err == nil) != legacy {
			t.Fatalf("legacy=%t: %v", legacy, err)
		}
	}
}
