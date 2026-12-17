// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/nationallibraryofnorway/gowarc/v6"
)

// ReadError gives CLI users a way to make a shared gzip member seekable.
func ReadError(err error) error {
	if errors.Is(err, gowarc.ErrGzipMemberTrailingData) {
		return fmt.Errorf("%w (recompress with warc convert warc --sequential-gzip into a fresh output directory)", err)
	}
	return err
}

func ErrorFrom(record gowarc.Record, err error) RecordError {
	return RecordError{offset: record.Offset, uncompressed: record.Space == gowarc.Uncompressed, Err: ReadError(err)}
}

type RecordError struct {
	offset       int64
	uncompressed bool
	Err          error
}

func (e RecordError) Unwrap() error {
	return e.Err
}

func (e RecordError) Error() string {
	if e.uncompressed {
		return fmt.Sprintf("uncompressed offset %d: %v", e.offset, e.Err)
	}
	return fmt.Sprintf("offset %d: %v", e.offset, e.Err)
}

func (e RecordError) OffsetAttr() slog.Attr {
	if e.uncompressed {
		return slog.Int64("uncompressedOffset", e.offset)
	}
	return slog.Int64("offset", e.offset)
}
