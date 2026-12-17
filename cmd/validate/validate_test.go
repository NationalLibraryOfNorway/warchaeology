// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

var testDataDir = filepath.Join("..", "..", "testdata")

func TestValidateFileOffset(t *testing.T) {
	record, err := os.ReadFile(filepath.Join(testDataDir, "warc", "single-record.warc"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "two-records.warc")
	if err := os.WriteFile(path, append(record, record...), 0600); err != nil {
		t.Fatal(err)
	}
	options := ValidateOptions{offset: int64(len(record))}
	result, err := options.handleFile(t.Context(), afero.NewOsFs(), path)
	if err != nil || result.Records() != 1 {
		t.Fatalf("validation at offset %d returned %v, %v", options.offset, result, err)
	}
}

func TestValidateFile(t *testing.T) {
	var tests = []struct {
		name string
		err  error
	}{
		{
			name: filepath.Join(testDataDir, "warc", "single-record.warc"),
		},
		{
			name: filepath.Join(testDataDir, "warc", "samsung-with-error", "rec-33318048d933-20240317162652059-0.warc.gz"),
			err:  io.ErrUnexpectedEOF,
		},
	}

	for _, tt := range tests {
		t.Run(filepath.Base(tt.name), func(t *testing.T) {
			options := &ValidateOptions{
				outputDir: t.TempDir(),
			}

			results, err := options.handleFile(t.Context(), afero.NewOsFs(), tt.name)
			if err != nil && !errors.Is(err, tt.err) {
				t.Fatalf("expected error %T: %v, got %T: %v", tt.err, tt.err, err, err)
			}

			if results.ErrorCount() > 0 {
				for _, err := range results.Errors() {
					t.Error(err)
				}
			}
		})
	}
}
