// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filter"
)

// NewReader applies CLI scan settings. Exact lookups bypass recovery.
func NewReader(input io.Reader, offset int64, force, sequential bool, options ...gowarc.WarcRecordOption) (*gowarc.Reader, error) {
	cfg := gowarc.ReaderConfig{Offset: offset}
	if sequential {
		cfg.Mode = gowarc.Sequential
	}
	if force {
		options = append(slices.Clip(options), gowarc.WithRecordRecovery())
	}
	return gowarc.NewReader(input, cfg, options...)
}

// LogRecovery reports recovery findings for commands without a per-file result.
func LogRecovery(path string) func(error) {
	return func(err error) {
		slog.Warn("WARC recovery", "path", path, "error", err)
	}
}

// RawFallback identifies a complete block with no verified parsed representation.
func RawFallback(validation []error) bool {
	for _, finding := range validation {
		if _, ok := finding.(*gowarc.RawBlockFallbackError); ok {
			return true
		}
	}
	return false
}

// ReportValidation forwards ordinary validation findings after selection.
// Records has already reported recovery, including for filtered records.
func ReportValidation(rec gowarc.Record, report func(error)) {
	for _, finding := range rec.Validation {
		switch finding.(type) {
		case *gowarc.SkippedBytesError, *gowarc.RawBlockFallbackError:
			continue
		}
		report(ErrorFrom(rec, finding))
	}
}

// Records reports recovery before selection and retains the original findings
// for consumers that need to distinguish raw and parsed blocks. Consumers own
// successful reads. A terminal error carries only metadata.
func Records(ctx context.Context, reader *gowarc.Reader, report func(error)) iter.Seq2[gowarc.Record, error] {
	return ProcessRecords(ctx, reader.Records(), func(_ gowarc.Record, err error) { report(err) }, nil)
}

// ProcessRecords lets conversion inspect a terminal record before it is closed.
// The callback borrows the input and can return a fresh replacement or omit it.
func ProcessRecords(ctx context.Context, input iter.Seq2[gowarc.Record, error], report func(gowarc.Record, error), terminal func(gowarc.Record, error) (gowarc.WarcRecord, error)) iter.Seq2[gowarc.Record, error] {
	return func(yield func(gowarc.Record, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(gowarc.Record{}, err)
			return
		}
		for rec, err := range input {
			for _, finding := range rec.Validation {
				switch cause := finding.(type) {
				case *gowarc.SkippedBytesError:
					report(rec, ErrorFrom(rec, fmt.Errorf("gap [%d, %d): %w", rec.Offset-cause.Count, rec.Offset, cause)))
				case *gowarc.RawBlockFallbackError:
					report(rec, ErrorFrom(rec, cause))
				}
			}
			if err != nil && terminal != nil && ctx.Err() == nil {
				replacement, failure := terminal(rec, err)
				err = errors.Join(failure, closeRecord(&rec))
				rec.WarcRecord = replacement
				if err == nil && replacement == nil {
					break
				}
			}
			if err != nil || ctx.Err() != nil {
				err = errors.Join(err, ctx.Err(), closeRecord(&rec))
				yield(rec, err)
				return
			}
			if !yield(rec, nil) {
				return
			}
			if ctx.Err() != nil {
				break
			}
		}
		// Cancellation may have happened during the final read at EOF.
		if err := ctx.Err(); err != nil {
			yield(gowarc.Record{}, err)
		}
	}
}

// Leave the offset and size available for diagnostics without passing a
// closed block to the next stage, even when Close itself fails.
func closeRecord(rec *gowarc.Record) error {
	err := rec.Close()
	rec.WarcRecord = nil
	return err
}

func Filter(seq iter.Seq2[gowarc.Record, error], accept func(gowarc.Record) bool) iter.Seq2[gowarc.Record, error] {
	if accept == nil {
		return seq
	}
	return func(yield func(gowarc.Record, error) bool) {
		for rec, err := range seq {
			if err != nil {
				yield(rec, err)
				return
			}
			if !accept(rec) {
				if err := closeRecord(&rec); err != nil {
					yield(rec, err)
					return
				}
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
	}
}

func Limit(seq iter.Seq2[gowarc.Record, error], limit int) iter.Seq2[gowarc.Record, error] {
	if limit <= 0 {
		return seq
	}

	return func(yield func(gowarc.Record, error) bool) {
		count := 0
		for rec, err := range seq {
			if err != nil {
				yield(rec, err)
				return
			}
			count++
			if !yield(rec, nil) {
				return
			}
			if count >= limit {
				return
			}
		}
	}
}

func Nth(seq iter.Seq2[gowarc.Record, error], n int) iter.Seq2[gowarc.Record, error] {
	return func(yield func(gowarc.Record, error) bool) {
		if n <= 0 {
			return
		}

		count := 0
		for rec, err := range seq {
			if err != nil {
				yield(rec, err)
				return
			}
			count++
			if count == n {
				yield(rec, nil)
				return
			}
			if err := closeRecord(&rec); err != nil {
				yield(rec, err)
				return
			}
		}
	}
}

func Skip(seq iter.Seq2[gowarc.Record, error], n int) iter.Seq2[gowarc.Record, error] {
	if n <= 0 {
		return seq
	}

	return func(yield func(gowarc.Record, error) bool) {
		skipped := 0
		for rec, err := range seq {
			if err != nil {
				yield(rec, err)
				return
			}
			if skipped < n {
				skipped++
				if err := closeRecord(&rec); err != nil {
					yield(rec, err)
					return
				}
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
	}
}

func Compose(seq iter.Seq2[gowarc.Record, error], recordFilter *filter.RecordFilter, nth int, limit int) iter.Seq2[gowarc.Record, error] {
	if recordFilter != nil {
		seq = Filter(seq, ByRecordFilter(recordFilter))
	}
	if nth > 0 {
		return Nth(seq, nth)
	}
	if limit > 0 {
		return Limit(seq, limit)
	}
	return seq
}

func ByRecordFilter(recordFilter *filter.RecordFilter) func(gowarc.Record) bool {
	if recordFilter == nil {
		return func(gowarc.Record) bool { return true }
	}
	return func(record gowarc.Record) bool {
		if record.WarcRecord == nil {
			return false
		}
		return recordFilter.Accept(record.WarcRecord)
	}
}

func ByRecordType(types ...gowarc.RecordType) func(gowarc.Record) bool {
	var mask gowarc.RecordType
	for _, t := range types {
		mask |= t
	}

	return func(record gowarc.Record) bool {
		if record.WarcRecord == nil {
			return false
		}
		return record.WarcRecord.Type()&mask != 0
	}
}

func ByContentType(substr string) func(gowarc.Record) bool {
	substr = strings.ToLower(substr)
	return func(record gowarc.Record) bool {
		if record.WarcRecord == nil {
			return false
		}
		ct := strings.ToLower(record.WarcRecord.WarcHeader().Get(gowarc.ContentType))
		return strings.Contains(ct, substr)
	}
}

func ByTargetURI(substr string) func(gowarc.Record) bool {
	return func(record gowarc.Record) bool {
		if record.WarcRecord == nil {
			return false
		}
		uri := record.WarcRecord.WarcHeader().Get(gowarc.WarcTargetURI)
		return strings.Contains(uri, substr)
	}
}

func And(predicates ...func(gowarc.Record) bool) func(gowarc.Record) bool {
	return func(record gowarc.Record) bool {
		for _, predicate := range predicates {
			if !predicate(record) {
				return false
			}
		}
		return true
	}
}

func Or(predicates ...func(gowarc.Record) bool) func(gowarc.Record) bool {
	return func(record gowarc.Record) bool {
		for _, predicate := range predicates {
			if predicate(record) {
				return true
			}
		}
		return false
	}
}

func Not(predicate func(gowarc.Record) bool) func(gowarc.Record) bool {
	return func(record gowarc.Record) bool {
		return !predicate(record)
	}
}
