// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/convert/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
)

func (o *ConvertWarcOptions) configureRepair(base []gowarc.WarcRecordOption) {
	o.verifyOptions = append(base, gowarc.WithPreserveUnsupportedDigests(),
		gowarc.WithBlockErrorPolicy(gowarc.ErrWarn),
		gowarc.WithLegacyChunkedDigest(o.only.Has(gowarc.RepairLegacyChunkedDigest)))
	// Apply header fixes in the reader. Keep embedded blocks intact until
	// we can stage and verify the edit against the original bytes.
	o.WarcRecordOptions = append(slices.Clip(o.verifyOptions), o.only.Options()...)
	o.WarcRecordOptions = append(o.WarcRecordOptions, gowarc.WithFixSyntaxErrors(false), gowarc.WithFixWarcFieldsBlockErrors(false))
}

func headerLineEnding(e *gowarc.SyntaxError) bool {
	return e.Kind == gowarc.MissingCR && (e.Location == gowarc.OuterHeader || e.Location == gowarc.VersionLine)
}

var errBlockCopy = errors.New("failed to copy retained WARC block")

func rebuild(source gowarc.WarcRecord, opts []gowarc.WarcRecordOption) (gowarc.WarcRecord, []error, error) {
	raw, err := source.Block().RawBytes()
	if err != nil {
		return nil, nil, errors.Join(errBlockCopy, err)
	}
	b := gowarc.NewRecordBuilderFromHeader(source.WarcHeader(), opts...)
	n, err := b.ReadFrom(raw)
	if err == nil && n != source.Block().Size() {
		err = fmt.Errorf("copied %d of %d bytes", n, source.Block().Size())
	}
	if err != nil {
		return nil, nil, errors.Join(errBlockCopy, err, b.Close())
	}
	return b.Build()
}

func reportCorrections(record gowarc.Record, result stat.Result, corrections []*gowarc.RepairedError) {
	if len(corrections) == 0 {
		return
	}
	result.IncrRepaired()
	for _, c := range corrections {
		result.RepairCounts().Count(string(c.Category), c.Dependent)
		if c.Category == gowarc.RepairLegacyChunkedDigest {
			result.IncrLegacy()
		}
		if c.PreExisting != nil {
			slog.Warn("Pre-existing digest mismatch before block repair", "path", result.Name(), "offset", record.Offset, "error", c.PreExisting)
		}
		slog.Warn("Repaired WARC record", "path", result.Name(), "offset", record.Offset, "category", c.Category, "field", c.Field, "original", c.Original, "corrected", c.Corrected, "dependent", c.Dependent, "triggeredBy", c.TriggeredBy, "error", c)
	}
}

// A raw block can also be indicated by an HTTP record without parsed headers.
func rawFinding(r gowarc.WarcRecord, findings []error) error {
	for _, issue := range findings {
		if _, ok := issue.(*gowarc.RawBlockFallbackError); ok {
			return issue
		}
	}
	if warc.UnparsedHTTP(r) {
		return &gowarc.RawBlockFallbackError{Err: errors.New("unparsed HTTP block retained")}
	}
	return nil
}

// Compare typed validation evidence across passes. Each input finding can
// account for at most one output finding, including repeated header fields.
func sameFinding(a, b error) bool {
	if x, ok := errors.AsType[*gowarc.RawBlockFallbackError](a); ok {
		y, match := errors.AsType[*gowarc.RawBlockFallbackError](b)
		return match && x.Content == y.Content && x.Kind == y.Kind
	}
	if x, ok := errors.AsType[*gowarc.HeaderFieldError](a); ok {
		y, match := errors.AsType[*gowarc.HeaderFieldError](b)
		return match && x.FieldName == y.FieldName && x.Kind == y.Kind && x.Msg == y.Msg
	}
	if x, ok := errors.AsType[*gowarc.DigestError](a); ok {
		y, match := errors.AsType[*gowarc.DigestError](b)
		return match && *x == *y
	}
	if x, ok := errors.AsType[*gowarc.ContentLengthError](a); ok {
		y, match := errors.AsType[*gowarc.ContentLengthError](b)
		return match && *x == *y
	}
	return errors.Is(a, b)
}

func consumeFinding(prior []error, issue error) bool {
	for i, old := range prior {
		if old != nil && sameFinding(old, issue) {
			prior[i] = nil
			return true
		}
	}
	return false
}

// A fallback block may already have had its header repaired by the reader.
// Undo those actions before staging a block edit so gowarc checks the original
// digest and a failed edit can publish the intact input.
func restoreHeader(rec gowarc.Record) []error {
	h := rec.WarcRecord.WarcHeader()
	var prior []error
	for _, issue := range rec.Validation {
		c, ok := issue.(*gowarc.RepairedError)
		if !ok {
			prior = append(prior, issue)
			continue
		}
		switch c.Category {
		case gowarc.RepairMissingDigests, gowarc.RepairMissingRecordID:
			h.Delete(c.Field)
		default:
			h.Set(c.Field, c.Original)
		}
		if c.Category != gowarc.RepairMissingDigests {
			prior = append(prior, c.Err)
		}
	}
	return prior
}

func (o *ConvertWarcOptions) needsBlockEdit(rec gowarc.Record) bool {
	// Unrestricted repair preserves captured content. Editing a retained
	// block requires an explicit request for that category.
	if len(o.only) == 0 {
		return false
	}
	for _, issue := range rec.Validation {
		if _, ok := issue.(*gowarc.RawBlockFallbackError); !ok {
			continue
		}
		category := o.only.Classify(rec.WarcRecord, issue)
		return (category == gowarc.RepairWarcFields || category == gowarc.RepairSyntax) && o.only.Has(category)
	}
	return false
}

// Keep the original alive until verification succeeds. A builder cannot
// reproduce reader-only findings such as a short record separator.
func (o *ConvertWarcOptions) stageBlock(rec gowarc.Record, prior []error) (output gowarc.WarcRecord, corrections []*gowarc.RepairedError, retErr error) {
	original := rec.WarcRecord
	opts := append(slices.Clip(o.verifyOptions), gowarc.WithVersion(original.Version()))
	candidate, actions, err := rebuild(original, append(slices.Clip(opts), o.only.Options()...))
	if err != nil {
		return nil, nil, err
	}
	defer func() { retErr = errors.Join(retErr, candidate.Close()) }()
	edited := false
	for _, issue := range actions {
		if c, ok := issue.(*gowarc.RepairedError); ok {
			corrections = append(corrections, c)
			if c.Category == gowarc.RepairWarcFields || c.Category == gowarc.RepairSyntax {
				edited = true
			}
		}
	}
	if !edited {
		return nil, nil, errors.New("embedded block could not be repaired safely")
	}
	verified, remaining, err := rebuild(candidate, opts)
	if err != nil {
		return nil, nil, err
	}
	if rawFinding(verified, remaining) != nil {
		return nil, nil, errors.Join(errors.New("repaired block failed to parse"), verified.Close())
	}
	if err := verifyLineEdit(original, verified, o.only.Classify(original, rawFinding(original, rec.Validation)) == gowarc.RepairWarcFields); err != nil {
		return nil, nil, errors.Join(err, verified.Close())
	}
	unmatched := slices.Clone(prior)
	for _, issue := range remaining {
		if !consumeFinding(unmatched, issue) {
			return nil, nil, errors.Join(fmt.Errorf("new validation finding: %w", issue), verified.Close())
		}
	}
	// Retain all findings except the fallback and issues actually corrected.
	for i, issue := range prior {
		if _, ok := issue.(*gowarc.RawBlockFallbackError); ok {
			prior[i] = nil
		}
	}
	for _, c := range corrections {
		if c.PreExisting != nil {
			consumeFinding(prior, c.PreExisting)
		}
		if !c.Dependent {
			consumeFinding(prior, c.Err)
		}
	}
	return verified, corrections, nil
}

func (o *ConvertWarcOptions) selective(writer warcwriterconfig.Writer, rec gowarc.Record, result stat.Result) (retErr error) {
	output, findings := rec.WarcRecord, rec.Validation
	retained := rawFinding(output, findings) != nil
	var before blockFingerprint
	if retained {
		var err error
		before, err = fingerprint(output)
		if err != nil {
			return err
		}
	}
	var corrections []*gowarc.RepairedError
	for _, issue := range findings {
		if syntax, ok := issue.(*gowarc.SyntaxError); ok {
			if !headerLineEnding(syntax) {
				return fmt.Errorf("cannot safely reconstruct WARC header: %w", issue)
			}
			if o.only.Has(gowarc.RepairSyntax) {
				corrections = append(corrections, &gowarc.RepairedError{Err: issue, Category: gowarc.RepairSyntax})
			} else {
				slog.Warn("Normalized WARC header line ending", "path", result.Name(), "offset", rec.Offset, "error", issue)
			}
		}
	}
	editBlock := o.needsBlockEdit(rec)
	if editBlock {
		findings = restoreHeader(rec)
		verified, actions, err := o.stageBlock(rec, findings)
		if verified != nil {
			defer func() { retErr = errors.Join(retErr, verified.Close()) }()
		}
		if err != nil {
			if _, ioFailure := errors.AsType[*os.PathError](err); ioFailure || errors.Is(err, errBlockCopy) || verified != nil {
				return err
			}
			result.AddError(warc.ErrorFrom(rec, err))
		} else {
			output = verified
			corrections = append(corrections, actions...)
		}
	}
	if !o.preserveVersion && output.Version() != o.WarcWriterConfig.WarcVersion {
		opts := append(slices.Clip(o.verifyOptions), gowarc.WithVersion(o.WarcWriterConfig.WarcVersion))
		converted, issues, err := rebuild(output, opts)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, converted.Close()) }()
		prior := slices.Clone(findings)
		for _, issue := range issues {
			if !consumeFinding(prior, issue) {
				findings = append(findings, issue)
			}
		}
		output = converted
	}
	for _, issue := range findings {
		switch e := issue.(type) {
		case *gowarc.RepairedError:
			corrections = append(corrections, e)
			continue
		case nil, *gowarc.SyntaxError, *gowarc.RawBlockFallbackError, *gowarc.SkippedBytesError:
			continue // accounted for separately
		}
		category := o.only.Classify(output, issue)
		if !o.only.Has(category) {
			result.RepairCounts().Unselected++
		}
		o.policy.Report(rec, result, warc.ErrorFrom(rec, issue))
	}
	if issue := rawFinding(output, findings); issue != nil {
		payload := o.only.RequestedPayloadRepair(output)
		selected := payload != "" || o.only.Has(o.only.Classify(output, issue))
		if len(o.only) > 0 && !selected {
			result.RepairCounts().Unselected++
		}
		warc.ReportRecovery(rec, result, warc.ErrorFrom(rec, issue))
		if payload != "" && !editBlock {
			result.AddError(warc.ErrorFrom(rec, fmt.Errorf("requested %s requires an unavailable payload", payload)))
		}
	}
	var after blockFingerprint
	if retained {
		var err error
		after, err = fingerprint(output)
		if err != nil {
			return err
		}
		if !editBlock && before != after {
			return errors.New("unexpected change to retained block")
		}
	}
	if err := conversion.WriteRecord(writer, output, result); err != nil {
		return err
	}
	if retained {
		logBlock(rec, result.Name(), before, after)
	}
	reportCorrections(rec, result, corrections)
	return nil
}
