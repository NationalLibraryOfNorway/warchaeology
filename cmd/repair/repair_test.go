// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package repair

import (
	"path/filepath"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
)

func TestRepairWarcFile(t *testing.T) {
	input := filepath.Join("..", "..", "testdata", "warc", "convert.warc")
	out := t.TempDir()
	writer, err := warcwriterconfig.New("test",
		warcwriterconfig.WithBufferTmpDir(t.TempDir()),
		warcwriterconfig.WithOutDir(out),
		warcwriterconfig.WithCompress(false),
		warcwriterconfig.WithOneToOneWriter(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	o := &RepairOptions{}
	o.WarcWriterConfig = writer
	defer testcheck.Close(t, o)
	o.PreserveVersion = true
	o.configureRepair([]gowarc.WarcRecordOption{gowarc.WithRawBlockFallback()})
	runner := o.Runner()
	runner.Publication = conversion.PublishWithRecordErrors
	result, err := runner.ConvertFile(t.Context(), afero.NewOsFs(), input, o.handleFile)
	if err != nil {
		t.Fatal(err)
	}
	// Two mismatches per record can be corrected. The short separator is still an error.
	if result.ErrorCount() != 1 || result.Repaired() != 2 || result.RepairCounts().Repairs != 4 {
		t.Fatalf("repaired=%d repairs=%d errors=%v", result.Repaired(), result.RepairCounts().Repairs, result.Errors())
	}
	wr, err := gowarc.Open(filepath.Join(out, filepath.Base(input)), gowarc.ReaderConfig{}, gowarc.WithStrictValidation())
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, wr)
	count := 0
	for record, err := range wr.Records() {
		if err != nil {
			t.Fatal(err)
		}
		testcheck.Close(t, record)
		if len(record.Validation) > 0 {
			t.Error(record.Validation)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("got %d records", count)
	}
}
