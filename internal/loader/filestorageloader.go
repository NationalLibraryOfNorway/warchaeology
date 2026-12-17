// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/filewalker"
)

type FileStorageLoader struct {
	ValidateSource func(context.Context, string, string, fs.FileInfo) error
}

type captureContextKey struct{}

func WithCapture(ctx context.Context, c *cdx.Capture) context.Context {
	return context.WithValue(ctx, captureContextKey{}, c)
}

func CaptureFromContext(ctx context.Context) *cdx.Capture {
	c, _ := ctx.Value(captureContextKey{}).(*cdx.Capture)
	return c
}

func expectedGeneration(ctx context.Context, ref string) string {
	c := CaptureFromContext(ctx)
	if c.GetRef() != ref {
		return ""
	}
	return c.GetGeneration()
}

func (f FileStorageLoader) RecordByStorageRef(ctx context.Context, storageRef string) (gowarc.WarcRecord, error) {
	return f.RecordAtExtent(ctx, storageRef, 0)
}

// RecordAtExtent bounds reader lookahead to the indexed physical record size.
func (f FileStorageLoader) RecordAtExtent(ctx context.Context, storageRef string, extent int64) (gowarc.WarcRecord, error) {
	filename, offset, err := cdx.ParseStorageRef(storageRef)
	if err != nil {
		return nil, err
	}
	file, err := filewalker.OpenSource(ctx, filename)
	if err != nil {
		return nil, err
	}
	if f.ValidateSource != nil {
		if err := f.checkSource(ctx, filename, expectedGeneration(ctx, storageRef), file); err != nil {
			return nil, errors.Join(err, file.Close())
		}
	}
	var stream io.Reader = file
	if extent > 0 {
		// Suppress Seek on the section reader. Its start is the physical WARC
		// offset passed to gowarc for reporting.
		stream = struct {
			io.Reader
			io.Closer
		}{io.NewSectionReader(file, offset, extent), file}
	}
	wf, err := gowarc.NewReader(stream, gowarc.ReaderConfig{Offset: offset}, gowarc.WithSyntaxErrorPolicy(gowarc.ErrIgnore), gowarc.WithSpecViolationPolicy(gowarc.ErrWarn))
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if err = ctx.Err(); err != nil {
		return nil, errors.Join(err, wf.Close())
	}
	rec, err := wf.Next()
	if err == nil && f.ValidateSource != nil {
		err = f.checkSource(ctx, filename, expectedGeneration(ctx, storageRef), file)
	}
	if err == nil && extent > 0 && rec.Size != extent {
		err = fmt.Errorf("record extent changed at offset %d", offset)
	}
	if err == nil && rec.Offset != offset {
		err = fmt.Errorf("no WARC record at indexed offset %d", offset)
	}
	closeErr := wf.Close()
	if err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr, rec.Close())
	}
	return rec.WarcRecord, nil
}

func (f FileStorageLoader) checkSource(ctx context.Context, source, generation string, file fs.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	return f.ValidateSource(ctx, source, generation, info)
}
