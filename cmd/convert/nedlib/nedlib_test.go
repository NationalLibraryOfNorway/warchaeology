// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package nedlib

import (
	"path/filepath"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	testDataDir = filepath.Join("..", "..", "..", "testdata")
)

func Test(t *testing.T) {
	tests := []struct {
		name      string
		wantError bool
	}{
		{
			name: filepath.Join(testDataDir, "nedlib", "nb-image", "b863a630196bce1a15ca86b40f34a2d5.meta"),
		},
		{
			name: filepath.Join(testDataDir, "nedlib", "nb-image", "e4a2d28bdf4c38b8f6f291f7c8c958d5.meta"),
		},
		{
			name:      filepath.Join(testDataDir, "nedlib", "bad", "df94a25cc254ba3c9765c5263b7ca6aa.meta"),
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filename, err := filepath.Abs(tt.name)
			if err != nil {
				t.Fatalf("failed to get absolute path: %v", err)
			}

			warcWriterConfig, err := warcwriterconfig.New("test",
				warcwriterconfig.WithBufferTmpDir(t.TempDir()),
				warcwriterconfig.WithOutDir(t.TempDir()),
				warcwriterconfig.WithWarcFileNameGenerator("nedlib"),
				warcwriterconfig.WithCompress(false),
			)
			if err != nil {
				t.Fatalf("failed to create warc writer config: %v", err)
			}

			o := &ConvertNedlibOptions{
				WarcWriterConfig: warcWriterConfig,
			}
			defer testcheck.Close(t, o)

			_, err = (conversion.RunOptions{Writer: o.WarcWriterConfig}).ConvertFile(t.Context(), afero.NewOsFs(), filename, o.handleFile)
			if (err != nil) != tt.wantError {
				t.Fatalf("ConvertFile() error = %v, wantError = %v", err, tt.wantError)
			}
		})
	}
}

func TestToOptionsInputHooksAndConcurrency(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	f := NewConvertNedlibFlags()
	cmd := &cobra.Command{Use: "nedlib"}
	f.AddFlags(cmd)
	if err := viper.BindPFlags(cmd.Flags()); err != nil {
		t.Fatal(err)
	}
	viper.Set(flag.OutputDir, t.TempDir())
	viper.Set(flag.TempDir, t.TempDir())
	if err := cmd.ParseFlags([]string{"--open-input-file-hook=go", "--close-input-file-hook=gofmt", "--concurrency=3"}); err != nil {
		t.Fatal(err)
	}

	o, err := f.ToOptions()
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, o)
	if got := o.OpenInputFileHook.Path(); got != "go" {
		t.Errorf("open hook = %q, want go", got)
	}
	if got := o.CloseInputFileHook.Path(); got != "gofmt" {
		t.Errorf("close hook = %q, want gofmt", got)
	}
	if o.Concurrency != 3 {
		t.Errorf("concurrency = %d, want 3", o.Concurrency)
	}
}
