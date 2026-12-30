// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
)

// WARCInput describes how to read and select records from a WARC file.
type WARCInput struct {
	Offset         int64
	Force          bool
	SequentialGzip bool
	RecordNum      int
	RecordCount    int
	ReaderOptions  []gowarc.WarcRecordOption
	OneToOne       bool
	Tail           TailPolicy
	Rebuild        warc.RebuildOptions
}

// WARCProcessor is local to a single file. Handle takes ownership of each selected record.
type WARCProcessor struct {
	Handle        func(warcwriterconfig.Writer, gowarc.Record, stat.Result, bool) error
	BeforeRecord  func(gowarc.Record)
	MissingDate   *time.Time
	DeferFallback bool
}

func (o WARCInput) ProcessFile(ctx context.Context, fs afero.Fs, path string, getWriter GetWriter, p WARCProcessor) (_ stat.Result, resultErr error) {
	file, err := fs.Open(path)
	if err != nil {
		return nil, err
	}

	opts := o.ReaderOptions
	if o.Tail == Salvage {
		opts = append(slices.Clip(opts), gowarc.WithPartialRecords())
	}
	warcFileReader, err := warc.NewReader(file, o.Offset, o.Force, o.SequentialGzip, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create warc file reader: %w", errors.Join(err, file.Close()))
	}
	defer func() { resultErr = errors.Join(resultErr, warcFileReader.Close()) }()

	var writer warcwriterconfig.Writer

	result := &Result{Result: stat.NewResult(path)}

	recovery := Recovery{
		Format:          "WARC",
		Policy:          o.Tail,
		Builder:         o.Rebuild.BuilderOptions,
		PreserveVersion: o.Rebuild.PreserveVersion,
		DeferFallback:   p.DeferFallback,
	}
	if !o.SequentialGzip {
		recovery.AlignedWARC = file
	}
	raw := recovery.Records(ctx, warcFileReader.Records(), path, result)
	records := warc.Compose(raw, nil, o.RecordNum, o.RecordCount)
	for record, err := range records {
		if ctx.Err() != nil {
			return result, errors.Join(err, ctx.Err(), record.Close())
		}
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}

		if p.BeforeRecord != nil {
			p.BeforeRecord(record)
		}
		if writer == nil || !o.OneToOne {
			warcDate, err := record.WarcRecord.WarcHeader().GetTime(gowarc.WarcDate)
			if err != nil {
				if p.MissingDate == nil {
					return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
				}
				// Use the configured date for naming only. Keep the original header.
				warcDate = *p.MissingDate
			}
			writer, err = getWriter(path, warcDate)
			if err != nil {
				return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
			}
		}
		err = p.Handle(writer, record, result, result.Tail == Salvage)
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}
	}
	return result, nil
}
