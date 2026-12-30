// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"errors"
	"log/slog"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
)

// Policy applies only to findings on completed records. Reader, framing,
// storage and cleanup errors always travel through the failure path.
type Policy struct {
	Strict bool
}

// Only direct, understood findings on complete records qualify. Never downgrade
// an aggregate error just because one of its causes concerns metadata.
func metadataCategory(rec gowarc.WarcRecord, field *gowarc.HeaderFieldError) string {
	switch field.Kind {
	case gowarc.UnknownRecordType:
		if field.FieldName == gowarc.WarcType {
			return "unknown-record-type"
		}
		return ""
	case gowarc.MissingRequiredField, gowarc.MissingRecommendedField, gowarc.InvalidFieldValue, gowarc.DuplicateField, gowarc.ProhibitedField, gowarc.InconsistentFields:
	default:
		return ""
	}
	switch field.FieldName {
	case "", gowarc.WarcType, gowarc.WarcRecordID, gowarc.WarcDate, gowarc.ContentLength, gowarc.WarcBlockDigest:
		return ""
	case gowarc.WarcPayloadDigest:
		if field.Kind != gowarc.MissingRequiredField || rec.Type() != gowarc.Revisit || rec.WarcHeader().Has(field.FieldName) {
			return ""
		}
		return "record-relationship"
	case gowarc.WarcSegmentNumber, gowarc.WarcSegmentOriginID, gowarc.WarcSegmentTotalLength,
		gowarc.WarcRefersTo, gowarc.WarcRefersToDate, gowarc.WarcRefersToTargetURI, gowarc.WarcConcurrentTo, gowarc.WarcProfile, gowarc.WarcWarcinfoID:
		return "record-relationship"
	case gowarc.WarcTruncated:
		if rec.Type() == gowarc.Revisit {
			return "record-relationship"
		}
	}
	return "warc-metadata"
}

func (p Policy) Report(rec gowarc.Record, result stat.Result, issue error) {
	e, ok := issue.(RecordError)
	field, header := e.Err.(*gowarc.HeaderFieldError)
	if !ok || p.Strict || rec.WarcRecord == nil || !header {
		result.AddError(issue)
		return
	}
	category := metadataCategory(rec.WarcRecord, field)
	switch category {
	case "":
		result.AddError(issue)
		return
	case "record-relationship":
		result.WarningCounts().RelationshipWarnings++
	default:
		result.WarningCounts().MetadataWarnings++
	}
	Warn(result, e, category, "field", field.FieldName, "reason", field.Kind, "recordID", rec.WarcRecord.WarcHeader().Get(gowarc.WarcRecordID))
}

func Warn(result stat.Result, issue RecordError, category string, extra ...any) {
	result.WarningCounts().Warnings++
	args := []any{"path", result.Name(), issue.OffsetAttr(), "category", category, "error", issue.Err}
	slog.Warn("Validation warning", append(args, extra...)...)
}

// ReportRecovery receives only direct recovery findings from ProcessRecords.
// A complete raw block still participates in independent block digest checks.
func ReportRecovery(rec gowarc.Record, result stat.Result, issue error) {
	e, ok := issue.(RecordError)
	if !ok {
		result.AddError(issue)
		return
	}
	raw, ok := e.Err.(*gowarc.RawBlockFallbackError)
	if !ok || rec.WarcRecord == nil {
		result.AddError(issue)
		return
	}
	h := rec.WarcRecord.WarcHeader()
	category := "embedded-content"
	if raw.Content != "" {
		category = "embedded-" + string(raw.Content)
	} else {
		switch media := strings.ToLower(h.Get(gowarc.ContentType)); {
		case strings.HasPrefix(media, gowarc.ApplicationWarcFields):
			category = "embedded-warc-fields"
		case strings.HasPrefix(media, gowarc.ApplicationHttp):
			category = "embedded-http"
			switch rec.WarcRecord.Type() {
			case gowarc.Request:
				category = "embedded-http-request"
			case gowarc.Response:
				category = "embedded-http-response"
			}
		}
	}
	result.WarningCounts().RawBlocks++
	Warn(result, e, category, "reason", raw.Kind, "recordID", h.Get(gowarc.WarcRecordID))
	if h.Has(gowarc.WarcPayloadDigest) && !h.Has(gowarc.WarcSegmentNumber) && rec.WarcRecord.Type() != gowarc.Revisit && rec.WarcRecord.Type() != gowarc.Continuation {
		result.WarningCounts().UnverifiedPayloadDigests++
		Warn(result, ErrorFrom(rec, errors.New("retained WARC-Payload-Digest could not be verified")), "unverified-payload-digest")
	}
}

// DiagnosticAttrs exposes the same field identifiers on errors and warnings.
func (e RecordError) DiagnosticAttrs() slog.Attr {
	category := slog.String("category", ErrorCategory(e))
	if d, ok := errors.AsType[*gowarc.DigestError](e.Err); ok {
		return slog.GroupAttrs("", category, slog.String("field", d.FieldName))
	}
	if h, ok := errors.AsType[*gowarc.HeaderFieldError](e.Err); ok {
		return slog.GroupAttrs("", category, slog.String("field", h.FieldName), slog.String("reason", string(h.Kind)))
	}
	return category
}

// ErrorCategory groups independently actionable validation failures.
func ErrorCategory(e RecordError) string {
	if _, ok := errors.AsType[*gowarc.DigestError](e.Err); ok {
		return "digest-mismatch"
	}
	if _, ok := errors.AsType[*gowarc.SkippedBytesError](e.Err); ok {
		return "skipped-bytes"
	}
	if _, ok := errors.AsType[*gowarc.HeaderFieldError](e.Err); ok {
		return "warc-header"
	}
	if _, ok := errors.AsType[*gowarc.ContentLengthError](e.Err); ok {
		return "content-length"
	}
	return "validation"
}
