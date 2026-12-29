// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v9/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v9/internal/warc"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/net/http/httpguts"
)

type TailPolicy string

const (
	Reject  TailPolicy = "reject"
	Drop    TailPolicy = "drop"
	Salvage TailPolicy = "salvage"
)

func AddTailFlag(cmd *cobra.Command) {
	cmd.Flags().String("incomplete-tail", string(Reject), "handle a damaged final record (reject, drop, salvage). Successful drop or salvage warns and exits 0 unless other errors occur")
}

func TailFromFlags() (TailPolicy, error) {
	p := TailPolicy(viper.GetString("incomplete-tail"))
	switch p {
	case Reject, Drop, Salvage:
		return p, nil
	default:
		return "", fmt.Errorf("invalid --incomplete-tail %q (expected reject, drop or salvage)", p)
	}
}

// Recovery is scoped to a single input. A replacement is always the last record.
type Recovery struct {
	AlignedWARC     io.ReaderAt
	Format          string
	Policy          TailPolicy
	Builder         []gowarc.WarcRecordOption
	Repair          bool
	PreserveVersion bool
	DeferFallback   bool
}

// Result keeps recovery counts out of the error count seen by input hooks.
// Recovered inputs never receive a clean checkpoint.
type Result struct {
	stat.Result
	Tail         TailPolicy
	skippedBytes int64
	gaps         int64
}

func hasRecovery(r stat.Result) bool {
	res, ok := r.(*Result)
	return ok && (res.Tail != "" || res.gaps > 0)
}

func (o RunOptions) publishable(r stat.Result) bool {
	if o.Repair || r.ErrorCount() == 0 {
		return true
	}
	// --force may publish despite skipped gaps, but still exits nonzero.
	res, ok := r.(*Result)
	return ok && res.ErrorCount() == res.gaps
}

func (r *Recovery) Records(ctx context.Context, input iter.Seq2[gowarc.Record, error], path string, result *Result) iter.Seq2[gowarc.Record, error] {
	warn := warc.LogRecovery(path)
	report := func(_ gowarc.Record, finding error) {
		if gap, ok := errors.AsType[*gowarc.SkippedBytesError](finding); ok {
			result.gaps++
			result.skippedBytes += gap.Count
			result.AddError(finding)
		} else if r.DeferFallback {
			// Classify raw block findings after record selection.
			return
		} else if r.Repair {
			result.AddError(finding)
		} else {
			warn(finding)
		}
	}
	return warc.ProcessRecords(ctx, input, report, func(rec gowarc.Record, cause error) (gowarc.WarcRecord, error) {
		// Never suppress a storage or cleanup error joined to a truncation.
		tail, ok := incompleteCause(cause)
		if !ok {
			if r.Policy != Drop || r.AlignedWARC == nil || rec.Space != gowarc.Physical {
				return nil, cause
			}
			size, err := corruptTailSize(ctx, r.AlignedWARC, rec, cause)
			if err != nil {
				return nil, err
			}
			finding := fmt.Errorf("%s %s offset=%d size=%d final=true action=drop: %w", r.Format, path, rec.Offset, size, cause)
			result.Tail = Drop
			result.skippedBytes += size
			warn(finding)
			return nil, nil
		}
		id := ""
		if rec.WarcRecord != nil {
			id = rec.WarcRecord.RecordId()
		}
		diagnostic := func(action string) error {
			format := r.Format
			if rec.Space == gowarc.Uncompressed {
				format += " (uncompressed)"
			}
			return fmt.Errorf("%s %s offset=%d size=%d id=%q stage=%s final=%t declared=%d available=%d action=%s: %w", format, path, rec.Offset, rec.Size, id, tail.Stage, tail.Final, tail.Expected, tail.Actual, action, cause)
		}
		if !tail.Final || r.Policy == Reject {
			return nil, diagnostic("reject")
		}
		if err := verifyIncompleteTail(ctx, r.AlignedWARC, rec); err != nil {
			return nil, errors.Join(diagnostic("reject"), err)
		}
		switch r.Policy {
		case Drop:
			result.Tail = Drop
			result.skippedBytes += rec.Size
			warn(diagnostic("drop"))
			return nil, nil
		case Salvage:
			opts := r.Builder
			if r.PreserveVersion && rec.WarcRecord != nil {
				opts = append(slices.Clip(opts), gowarc.WithVersion(rec.WarcRecord.Version()))
			}
			wr, err := rebuild(rec.WarcRecord, tail, opts)
			if err != nil {
				return nil, errors.Join(diagnostic("reject"), err)
			}
			result.Tail = Salvage
			warn(diagnostic("salvage"))
			return wr, nil
		default:
			return nil, diagnostic("reject")
		}
	})
}

func incompleteCause(err error) (*gowarc.IncompleteRecordError, bool) {
	for ; err != nil; err = errors.Unwrap(err) {
		if tail, ok := err.(*gowarc.IncompleteRecordError); ok {
			return tail, true
		}
	}
	return nil, false
}

func rebuild(src gowarc.WarcRecord, tail *gowarc.IncompleteRecordError, opts []gowarc.WarcRecordOption) (gowarc.WarcRecord, error) {
	if src == nil || src.Block() == nil || tail.Actual < 0 || tail.Expected < tail.Actual {
		return nil, errors.New("cannot salvage without a retained block and known length")
	}
	h := src.WarcHeader()
	for _, name := range []string{gowarc.WarcType, gowarc.WarcRecordID, gowarc.WarcDate, gowarc.ContentLength} {
		if len(h.GetAll(name)) != 1 || h.Get(name) == "" {
			return nil, fmt.Errorf("missing or ambiguous %s", name)
		}
	}
	if length, err := src.ContentLength(); err != nil || length != tail.Expected {
		return nil, errors.New("inconsistent declared block length")
	}
	if _, err := h.GetTime(gowarc.WarcDate); err != nil {
		return nil, err
	}
	if src.Type() == 0 || src.Type() == gowarc.Revisit || src.Type() == gowarc.Continuation || h.Has(gowarc.WarcSegmentNumber) || h.Has(gowarc.WarcSegmentOriginID) || h.Has(gowarc.WarcSegmentTotalLength) {
		return nil, errors.New("cannot safely reconstruct unknown, revisit or segmented record")
	}
	raw, err := src.Block().RawBytes()
	if err != nil {
		return nil, err
	}
	short := tail.Actual < tail.Expected
	opts = append(slices.Clip(opts), gowarc.WithSkipParseBlock(), gowarc.WithAddMissingDigest(false))
	rb := gowarc.NewRecordBuilder(src.Type(), opts...)
	for _, field := range *h {
		switch field.Name {
		case gowarc.WarcType, gowarc.ContentLength:
			continue
		case gowarc.WarcBlockDigest, gowarc.WarcPayloadDigest, gowarc.WarcTruncated:
			if short {
				continue
			}
		}
		rb.AddWarcHeader(field.Name, field.Value)
	}
	hash := sha256.New()
	if short {
		raw = io.TeeReader(raw, hash)
	}
	n, err := rb.ReadFrom(raw)
	if err == nil && n != tail.Actual {
		err = fmt.Errorf("retained block has %d bytes, expected %d", n, tail.Actual)
	}
	if err != nil {
		return nil, errors.Join(err, rb.Close())
	}
	if short {
		reason := h.Get(gowarc.WarcTruncated)
		if len(h.GetAll(gowarc.WarcTruncated)) != 1 || !httpguts.ValidHeaderFieldName(reason) {
			reason = "unspecified"
		}
		rb.AddWarcHeader(gowarc.WarcTruncated, reason)
		digest := fmt.Sprintf("sha256:%x", hash.Sum(nil))
		rb.AddWarcHeader(gowarc.WarcBlockDigest, digest)
		if src.Type() == gowarc.Resource && !strings.HasPrefix(strings.ToLower(h.Get(gowarc.ContentType)), "application/http") {
			rb.AddWarcHeader(gowarc.WarcPayloadDigest, digest)
		}
	}
	wr, findings, err := rb.Build()
	if err != nil {
		return nil, err
	}
	if len(findings) > 0 {
		return nil, errors.Join(errors.Join(findings...), wr.Close())
	}
	return wr, nil
}
