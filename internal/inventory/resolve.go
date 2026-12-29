// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcdigest"
)

type MissingTarget struct{ Link *Entry }

func (e *MissingTarget) Error() string { return "missing revisit target" }

func (e *MissingTarget) Target() string {
	c := e.Link.Capture
	if c.GetRoi() != "" {
		return c.GetRoi()
	}
	return c.GetRou() + " " + c.GetRod().AsTime().UTC().Format("2006-01-02T15:04:05.999999999Z")
}

func (s *Store) Resolve(ctx context.Context, e *Entry) (*Entry, []*Entry, error) {
	return ResolveChain(ctx, e, nil, s.LookupTarget)
}

func ResolveChain(ctx context.Context, e, backup *Entry, lookup func(context.Context, *cdx.Capture) (*Entry, error)) (*Entry, []*Entry, error) {
	chain, err := followChain(ctx, e, func(current *Entry, _ int) (*Entry, error) {
		target, err := lookup(ctx, current.Capture)
		if err != nil {
			return nil, err
		}
		if target == nil && backup != nil && TargetMatches(current.Capture, backup.Capture) {
			target = backup
		}
		if target == nil {
			return nil, &MissingTarget{Link: current}
		}
		return target, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return chain[len(chain)-1], chain[1:], nil
}

type chainLink struct {
	revisit, payload, segmented, truncated bool
	profile, issue                         string
}

func (e *Entry) sameLocation(other *Entry) bool { return e.Capture.GetRef() == other.Capture.GetRef() }
func (e *Entry) matches(target *Entry) bool     { return TargetMatches(e.Capture, target.Capture) }
func (e *Entry) link() chainLink {
	kind := e.Capture.GetSrt()
	link := chainLink{
		revisit: kind == "revisit", payload: kind == "response" || kind == "resource" || kind == "revisit",
		segmented: e.Segmented, truncated: e.Truncated, profile: e.Profile,
	}
	if e.Issue == invalidRevisitDate {
		link.issue = e.Issue
	}
	return link
}

type chainRecord[T any] interface {
	sameLocation(T) bool
	matches(T) bool
	link() chainLink
}

// followChain keeps the traversal rules identical for compact headers and
// measured entries. Only lookup knows how to disambiguate using evidence.
func followChain[T chainRecord[T]](ctx context.Context, row T, lookup func(T, int) (T, error)) ([]T, error) {
	var chain []T
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, previous := range chain {
			if previous.sameLocation(row) {
				return nil, ReferenceError("revisit reference cycle")
			}
		}
		if len(chain) >= 32 {
			return nil, ReferenceError("revisit chain exceeds 32 records")
		}
		link := row.link()
		if link.issue != "" {
			return nil, ReferenceError(link.issue)
		}
		if link.segmented {
			return nil, ReferenceError("unsupported segmented payload dependency")
		}
		if len(chain) > 0 {
			if !link.payload {
				return nil, ReferenceError("unsupported payload donor type")
			}
			if !chain[len(chain)-1].matches(row) {
				return nil, ReferenceError("conflicting target URI or date")
			}
			if link.truncated {
				return nil, ReferenceError("truncated donor")
			}
		}
		chain = append(chain, row)
		if !link.revisit {
			return chain, nil
		}
		if link.profile != gowarc.ProfileIdenticalPayloadDigestV1_0 && link.profile != gowarc.ProfileIdenticalPayloadDigestV1_1 {
			return nil, ReferenceError(fmt.Sprintf("unsupported revisit profile %q", link.profile))
		}
		next, err := lookup(row, len(chain))
		if err != nil {
			return nil, err
		}
		row = next
	}
}

func TargetMatches(link, candidate *cdx.Capture) bool {
	return (link.GetRoi() != "" || link.GetRou() != "" && link.GetRod() != nil) &&
		(link.GetRoi() == "" || link.GetRoi() == candidate.GetRid()) &&
		(link.GetRou() == "" || link.GetRou() == candidate.GetUri()) &&
		(link.GetRod() == nil || link.GetRod().AsTime().Equal(candidate.GetSts().AsTime()))
}

func (s *Store) LookupTarget(ctx context.Context, c *cdx.Capture) (*Entry, error) {
	if c.GetRoi() != "" {
		found, err := s.ByID(ctx, c.GetRoi())
		if errors.Is(err, ErrConflictingID) {
			return nil, errors.New("ambiguous revisit target")
		}
		return found, err
	}
	if c.GetRou() == "" || c.GetRod() == nil {
		return nil, errors.New("revisit lacks an explicit ID or exact URI and date")
	}
	visit := func(accept func(*Entry) error) error {
		key := cdx.CanonicalKey(c.GetRou())
		return s.entriesByPrefix(ctx, urlLookupPrefix(key), func(e *Entry) error {
			candidate := e.Capture
			if candidate.GetUri() != c.GetRou() || !candidate.GetSts().AsTime().Equal(c.GetRod().AsTime()) {
				return nil
			}
			switch candidate.GetSrt() {
			case "response", "resource", "revisit":
				return accept(e)
			default:
				return nil
			}
		})
	}
	if s.measureEvidence {
		return SelectTarget(c.GetDig(), visit, func(*Entry) error { return nil })
	}
	var found *Entry
	err := visit(func(e *Entry) error {
		// Only exclude differing digests when labels use the same algorithm.
		a, _, _ := strings.Cut(c.GetDig(), ":")
		b, _, _ := strings.Cut(e.Capture.GetDig(), ":")
		if a != "" && strings.EqualFold(a, b) && !warcdigest.Equal(c.GetDig(), e.Capture.GetDig()) {
			return nil
		}
		if found == nil {
			found = e
		} else if found.Fingerprint != e.Fingerprint {
			return errors.New("ambiguous revisit target")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// SelectTarget resolves an exact URI/date lookup. A digest can disambiguate
// captures at that identity after their bytes have been measured.
func SelectTarget(label string, visit func(func(*Entry) error) error, measure func(*Entry) error) (*Entry, error) {
	return selectTarget(visit, func(e *Entry) (string, bool, error) {
		if err := measure(e); err != nil {
			return "", false, err
		}
		return e.Fingerprint, e.Audit.matchesTarget(label, e.Capture.GetSrt() == "revisit"), nil
	})
}

func (e *Evidence) matchesTarget(label string, revisit bool) bool {
	return e.Matches(label) || e.Declared != "" && MatchesDigest(e.Stored, label) ||
		revisit && warcdigest.Equal(label, e.Declared)
}

// Measure only when the exact URI and date identify multiple candidates.
// Keep one representative per decision, even for a heavily repeated URL.
func selectTarget[T any](visit func(func(*T) error) error, measure func(*T) (string, bool, error)) (*T, error) {
	var first, matching *T
	var firstKey, matchingKey string
	var firstChecked, ambiguous, ambiguousMatch bool
	check := func(e *T) error {
		key, match, err := measure(e)
		if err != nil {
			return err
		}
		if !firstChecked {
			firstKey, firstChecked = key, true
		} else if firstKey != key {
			ambiguous = true
		}
		if match {
			if matching == nil {
				matching, matchingKey = e, key
			} else if matchingKey != key {
				ambiguousMatch = true
			}
		}
		return nil
	}
	err := visit(func(e *T) error {
		if first == nil {
			first = e
			return nil
		}
		if !firstChecked {
			if err := check(first); err != nil {
				return err
			}
		}
		return check(e)
	})
	if err != nil {
		return nil, err
	}
	if !ambiguous {
		return first, nil
	}
	if matching == nil || ambiguousMatch {
		return nil, ReferenceError("ambiguous revisit target")
	}
	return matching, nil
}

func (s *Store) Reconstruct(ctx context.Context, e *Entry) (gowarc.WarcRecord, error) {
	donor, chain, err := s.Resolve(ctx, e)
	if err != nil {
		return nil, err
	}
	return RebuildChain(ctx, e, donor, chain)
}

func RebuildChain(ctx context.Context, e, donor *Entry, chain []*Entry) (gowarc.WarcRecord, error) {
	links := append([]*Entry{e}, chain...)
	l := loader.FileStorageLoader{}
	return RebuildRecords(len(links), func(i int) (gowarc.WarcRecord, error) {
		if i == len(links)-1 {
			return l.RecordAtExtent(ctx, donor.Capture.GetRef(), donor.Capture.GetRle())
		}
		return l.RecordAtExtent(ctx, links[i].Capture.GetRef(), links[i].Capture.GetRle())
	})
}

// RebuildRecords reads a resolved chain from the full donor back to the requested capture.
func RebuildRecords(count int, load func(int) (gowarc.WarcRecord, error)) (gowarc.WarcRecord, error) {
	wr, err := load(count - 1)
	if err != nil {
		return nil, err
	}
	if err = VerifyRecord(wr); err != nil {
		_ = wr.Close()
		return nil, err
	}
	// Validate every link's payload digest, including intermediate revisits.
	for i := count - 2; i >= 0; i-- {
		capture, err := load(i)
		if err != nil {
			_ = wr.Close()
			return nil, err
		}
		if err = VerifyBlock(capture); err != nil {
			return nil, errors.Join(err, capture.Close(), wr.Close())
		}
		if err = verifyPayload(wr, capture.WarcHeader().Get(gowarc.WarcPayloadDigest)); err != nil {
			return nil, errors.Join(err, capture.Close(), wr.Close())
		}
		rebuilt, buildErr := loader.ReconstructIdentical(capture, wr)
		closeErr := errors.Join(capture.Close(), wr.Close())
		if buildErr != nil || closeErr != nil {
			if rebuilt != nil {
				_ = rebuilt.Close()
			}
			return nil, errors.Join(buildErr, closeErr)
		}
		wr = rebuilt
		if err = VerifyRecord(wr); err != nil {
			return nil, errors.Join(err, wr.Close())
		}
	}
	return wr, nil
}

func PayloadReader(wr gowarc.WarcRecord) (io.Reader, error) {
	if block, ok := wr.Block().(gowarc.PayloadBlock); ok {
		return block.PayloadBytes()
	}
	return wr.Block().RawBytes()
}

func PayloadHash(wr gowarc.WarcRecord) (string, error) {
	r, err := PayloadReader(wr)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), err
}

func VerifyBlock(wr gowarc.WarcRecord) error {
	if err := wr.Block().Cache(); err != nil {
		return err
	}
	r, err := wr.Block().RawBytes()
	if err != nil {
		return err
	}
	return warcdigest.Verify(wr.WarcHeader().Get(gowarc.WarcBlockDigest), r)
}

func VerifyRecord(wr gowarc.WarcRecord) error {
	if length, err := wr.ContentLength(); err != nil || length != wr.Block().Size() {
		return errors.New("invalid content length")
	}
	if err := VerifyBlock(wr); err != nil {
		return err
	}
	return verifyPayload(wr, wr.WarcHeader().Get(gowarc.WarcPayloadDigest))
}

func verifyPayload(wr gowarc.WarcRecord, label string) error {
	r, err := PayloadReader(wr)
	if err != nil {
		return err
	}
	return warcdigest.Verify(label, r)
}

func (s *Store) ResolveWithBackup(ctx context.Context, e, backup *Entry) (*Entry, []*Entry, error) {
	return ResolveChain(ctx, e, backup, s.LookupTarget)
}
