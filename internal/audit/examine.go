// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcdigest"
)

func (a *Run) assess(ctx context.Context, e *inventory.Entry, originals *Run, checkPayload func(*inventory.Entry, []*inventory.Entry) bool, checkID bool) (Finding, *inventory.Entry, error) {
	c := e.Capture
	f := Finding{ID: c.GetRid(), Offset: c.GetOffset()}
	var err error
	f.File, err = a.LocalFile(e)
	if err != nil {
		return f, nil, err
	}
	if checkID {
		_, idErr := a.ByID(ctx, c.GetRid())
		if diskspace.Exhausted(idErr) {
			return f, nil, idErr
		}
		if idErr != nil {
			f.Status = "conflicting-id"
			f.Detail = idErr.Error()
			return f, nil, nil
		}
	}
	if e.Audit == nil && e.Issue != "" {
		f.Status, f.Detail = "invalid-record", e.Issue
		return f, nil, nil
	}
	if c.GetSrt() != "revisit" {
		if e.Audit == nil {
			return f, nil, nil
		}
		if e.Audit.Issue == inventory.UnparsedHTTPHeaders {
			f.Status, f.Detail = "invalid-record", inventory.UnparsedHTTPHeaders
		} else if LegacyDonor(e) {
			f.Status = "legacy-chunked-digest"
			f.Digest = e.Audit.Declared
		} else if e.Audit.Issue != "" || e.Issue != "" {
			f.Status = "invalid-record"
			f.Detail = strings.TrimSpace(e.Issue + " " + e.Audit.Issue)
		}
		return f, nil, nil
	}
	f.Digest = c.GetDig()
	donor, chain, err := a.Resolve(ctx, e, nil)
	if diskspace.Exhausted(err) {
		return f, nil, err
	}
	var missing *inventory.MissingTarget
	if errors.As(err, &missing) {
		f.Target = missing.Target()
		f.Status = "directly-dangling"
		if missing.Link.Capture.GetRef() != c.GetRef() {
			f.Status = "transitively-dangling"
		}
	} else if err != nil {
		f.Status = "unverifiable"
		f.Detail = err.Error()
	} else {
		if checkPayload != nil && !checkPayload(e, chain) {
			f.Status = "reference-resolved"
			return f, nil, nil
		}
		if err := a.MeasureChain(ctx, e, chain); err != nil {
			return f, nil, err
		}
		f.Status, f.Detail = AssessChain(e, donor, chain)
	}
	var original *inventory.Entry
	if originals != nil {
		original, err = originals.ByID(ctx, c.GetRid())
		if diskspace.Exhausted(err) {
			return f, nil, err
		}
		if err != nil {
			f.Status = "unverifiable"
			f.Detail = err.Error()
			return f, nil, nil
		}
		if original != nil {
			oc := original.Capture
			if oc.GetUri() != c.GetUri() || !oc.GetSts().AsTime().Equal(c.GetSts().AsTime()) {
				f.Status = "original-identity-conflict"
				return f, nil, nil
			}
			if oc.GetSrt() == "revisit" {
				if f.Status == "output-consistent" {
					f.Status = "pre-existing-revisit"
				}
				return f, nil, nil
			}
			if err := originals.Measure(ctx, original); err != nil {
				return f, nil, err
			}
			if !ValidFull(original) && !StaleOriginal(original) {
				f.Detail = "original cannot be verified"
				if f.Status == "output-consistent" {
					f.Status = "unverifiable"
				}
				return f, nil, nil
			}
			if f.Status == "output-consistent" {
				if original.Audit.Header != e.Audit.Header || oc.GetSrt() != donor.Capture.GetSrt() || original.Audit.Payload["sha256"] != donor.Audit.Payload["sha256"] {
					f.Status = "original-mismatch"
				} else {
					f.Status = "original-verified"
				}
			}
		}
	}
	if original != nil && StaleOriginal(original) {
		f.Detail = "original payload header contradicts original bytes; original block digest verified"
	}
	return f, original, nil
}

// AssessChain checks the resolved donor and every revisit against the same
// stored and transfer-decoded payload evidence, regardless of donor location.
func AssessChain(e, donor *inventory.Entry, chain []*inventory.Entry) (string, string) {
	if donor.Audit.Issue == inventory.UnparsedHTTPHeaders {
		return "unverifiable", fmt.Sprintf("donor %s: %s", donor.Capture.GetRid(), inventory.UnparsedHTTPHeaders)
	}
	status := "output-consistent"
	if LegacyDonor(donor) {
		status = "legacy-chunked-digest"
	}
	for _, link := range append([]*inventory.Entry{e}, chain...) {
		if link.Issue != "" || (link.Audit.Issue != "" && (link != donor || !LegacyDonor(donor))) {
			return "invalid-record", strings.TrimSpace(link.Issue + " " + link.Audit.Issue)
		}
		if link.Capture.GetSrt() != "revisit" {
			continue
		}
		switch donor.Capture.GetSrt() {
		case "response":
			if link.Audit.ResponseFramingError != "" {
				return "unverifiable", link.Audit.ResponseFramingError
			}
			if n := link.Audit.ResponseEntityLength; n != nil && *n != donor.Capture.GetPle() {
				return "unverifiable", fmt.Sprintf("response revisit expects %d payload bytes, donor supplied %d", *n, donor.Capture.GetPle())
			}
		case "resource":
			if link.Audit.ResourceFramingError != "" {
				return "unverifiable", link.Audit.ResourceFramingError
			}
			if n := link.Audit.ResourceEntityLength; n != nil && *n != donor.Capture.GetPle() {
				return "unverifiable", "resource revisit length differs from donor payload"
			}
		}
		label := link.Audit.Declared
		if _, _, err := warcdigest.Parse(label); err != nil {
			return "unverifiable", err.Error()
		}
		if donor.Audit.Matches(label) {
			continue
		}
		if !inventory.MatchesDigest(donor.Audit.Stored, label) || donor.Audit.Declared == "" {
			return "digest-mismatch", link.Capture.GetRid()
		}
		status = "legacy-chunked-digest"
	}
	return status, ""
}

// Examine checks the stored entries and emits findings. Recovery may also plan a repair for each finding.
func (a *Run) Examine(ctx context.Context, originals *Run, onFinding func(record *inventory.Entry, finding Finding, original *inventory.Entry) error) error {
	return a.ExamineAffected(ctx, originals, nil, onFinding)
}

// ExamineAffected checks all references and measures the selected resolved chains.
func (a *Run) ExamineAffected(ctx context.Context, originals *Run, checkPayload func(*inventory.Entry, []*inventory.Entry) bool, onFinding func(*inventory.Entry, Finding, *inventory.Entry) error) error {
	var previousID string
	return a.VisitEntries(ctx, func(e *inventory.Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Capture.GetSrt() == "revisit" {
			a.Summary.Revisits++
		}
		id := e.Capture.GetRid()
		checkID := a.headers == nil || e.Capture.GetSrt() == "revisit" || previousID == id
		previousID = id
		if !checkID && e.Issue == "" {
			return nil
		}
		f, original, err := a.assess(ctx, e, originals, checkPayload, checkID)
		if err != nil {
			return err
		}
		if f.Status == "" {
			return nil
		}
		if !f.Resolved() {
			a.Failed = true
		}
		if f.Target != "" {
			var seen bool
			k := "x/missing/" + inventory.HashString(f.Target)
			err = a.Inventory.Get(k, &seen)
			if errors.Is(err, badger.ErrKeyNotFound) {
				a.Summary.Missing++
				err = a.Inventory.Put(k, true)
			}
			if err != nil {
				return err
			}
		}
		if onFinding != nil {
			if err := onFinding(e, f, original); err != nil {
				return err
			}
		}
		return a.AddFinding(f)
	})
}

func LegacyDonor(e *inventory.Entry) bool {
	return e != nil && e.Audit != nil && e.Issue == "" && !e.Truncated && !e.Segmented && e.Audit.Issue == "donor payload digest mismatch" && inventory.MatchesDigest(e.Audit.Stored, e.Audit.Declared)
}

func ValidFull(e *inventory.Entry) bool {
	return e != nil && e.Audit != nil && !e.Truncated && !e.Segmented && e.Issue == "" && e.Audit.Issue == "" && e.Audit.Payload["sha256"] != ""
}

func StaleOriginal(e *inventory.Entry) bool {
	return e != nil && e.Audit != nil && !e.Truncated && !e.Segmented && e.Issue == "" && e.Audit.Issue == "donor payload digest mismatch" && e.Audit.BlockVerified && e.Audit.Payload["sha256"] != ""
}
