// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/badgeropts"
)

// ReferenceRecord contains only the WARC headers needed for reference checks.
type ReferenceRecord struct {
	ID         string            `json:"i,omitempty"`
	Type       gowarc.RecordType `json:"t"`
	URI        string            `json:"u,omitempty"`
	Date       string            `json:"d,omitempty"`
	Profile    string            `json:"p,omitempty"`
	TargetID   string            `json:"ri,omitempty"`
	TargetURI  string            `json:"ru,omitempty"`
	Context    string            `json:"c,omitempty"`
	TargetDate string            `json:"rd,omitempty"`
	Issue      string            `json:"e,omitempty"`
	Segmented  bool              `json:"s,omitempty"`
	Truncated  bool              `json:"tr,omitempty"`
}

// referenceURI removes only the optional WARC 1.0 delimiters. Keep the
// original header intact and compare the enclosed URI byte for byte.
func referenceURI(version *gowarc.WarcVersion, value string) string {
	if version == gowarc.V1_0 && strings.HasPrefix(value, "<") && strings.HasSuffix(value, ">") {
		return value[1 : len(value)-1]
	}
	return value
}

func ReferenceHeaders(record gowarc.WarcRecord) ReferenceRecord {
	r := ReferenceRecord{ID: record.RecordId(), Type: record.Type()}
	if r.ID == "" {
		r.Issue = "missing record ID"
	}
	h := record.WarcHeader()
	r.Segmented = h.Has(gowarc.WarcSegmentNumber) || h.Has(gowarc.WarcSegmentOriginID) || h.Has(gowarc.WarcSegmentTotalLength)
	if !r.PayloadType() {
		return r
	}
	r.URI = referenceURI(record.Version(), h.Get(gowarc.WarcTargetURI))
	if date, err := record.Date(); err == nil {
		r.Date = date.UTC().Format(time.RFC3339Nano)
	} else if r.Issue == "" {
		r.Issue = "invalid capture date"
	}
	if r.Type == gowarc.Revisit {
		ref, _ := record.RevisitRef()
		r.Profile, r.TargetID, r.TargetURI = ref.Profile, ref.TargetRecordId, referenceURI(record.Version(), ref.TargetUri)
		if h.Has(gowarc.WarcRefersToDate) {
			if date, err := h.GetTime(gowarc.WarcRefersToDate); err == nil {
				r.TargetDate = date.UTC().Format(time.RFC3339Nano)
			} else {
				r.Issue = "invalid revisit target date"
			}
		}
	} else {
		r.Truncated = h.Has(gowarc.WarcTruncated)
	}
	return r
}

func (r ReferenceRecord) PayloadType() bool {
	return r.Type == gowarc.Response || r.Type == gowarc.Resource || r.Type == gowarc.Revisit
}

func (r ReferenceRecord) NeedsURI() bool {
	return r.Type == gowarc.Revisit && r.Issue == "" && !r.Segmented &&
		(r.Profile == gowarc.ProfileIdenticalPayloadDigestV1_0 || r.Profile == gowarc.ProfileIdenticalPayloadDigestV1_1) &&
		r.TargetID == "" && r.TargetURI != "" && r.TargetDate != ""
}

type ReferenceLocation struct {
	File   uint64
	Offset int64
}

type ReferenceOccurrence struct {
	Extent int64
	Digest string
	ReferenceRecord
	ReferenceLocation
}

// ReferenceIndex is a scratch inventory. Scanners write disjoint occurrence keys.
type ReferenceIndex struct {
	*Store
}

func OpenReferenceIndex(dir string) (*ReferenceIndex, error) {
	store, err := Open(badgeropts.DefaultOptions(dir).WithLogger(nil), CaptureMetadata)
	if err != nil {
		return nil, err
	}
	return &ReferenceIndex{Store: store}, nil
}

// FileBytes reports apparent scratch file sizes, including Badger preallocation.
func (s *ReferenceIndex) FileBytes() int64 {
	dir := s.db.Opts().Dir
	files, _ := os.ReadDir(dir)
	var size int64
	for _, file := range files {
		if info, err := file.Info(); err == nil {
			size += info.Size()
		}
	}
	return size
}

func (s *ReferenceIndex) Batch() *badger.WriteBatch {
	batch := s.db.NewWriteBatch()
	batch.SetMaxPendingTxns(1)
	return batch
}

const (
	recordPrefix = "r/"
	uriPrefix    = "u/"
)

func referenceKey(prefix, identity string) []byte {
	digest := sha256.Sum256([]byte(identity))
	return append([]byte(prefix), digest[:]...)
}

func occurrenceKey(record ReferenceRecord, location ReferenceLocation) []byte {
	key := binary.BigEndian.AppendUint64(referenceKey(recordPrefix, record.ID), location.File)
	return binary.BigEndian.AppendUint64(key, uint64(location.Offset))
}

type referenceValue struct {
	ReferenceRecord
	Extent int64  `json:"n,omitempty"`
	Digest string `json:"dg,omitempty"`
}

// Register makes a source immediately visible to subsequent lookups.
func (s *ReferenceIndex) Register(row ReferenceOccurrence) error {
	return s.db.Update(func(tx *badger.Txn) error { return PutReference(tx, row) })
}

func PutReference(batch interface{ Set([]byte, []byte) error }, row ReferenceOccurrence) error {
	value, err := json.Marshal(referenceValue{row.ReferenceRecord, row.Extent, row.Digest})
	if err != nil {
		return err
	}
	return batch.Set(occurrenceKey(row.ReferenceRecord, row.ReferenceLocation), value)
}

func decodeOccurrence(item *badger.Item) (ReferenceOccurrence, error) {
	key := item.Key()
	row := ReferenceOccurrence{ReferenceLocation: ReferenceLocation{
		File: binary.BigEndian.Uint64(key[len(key)-16:]), Offset: int64(binary.BigEndian.Uint64(key[len(key)-8:])),
	}}
	var value referenceValue
	err := item.Value(func(b []byte) error { return json.Unmarshal(b, &value) })
	row.ReferenceRecord, row.Extent, row.Digest = value.ReferenceRecord, value.Extent, value.Digest
	return row, err
}

func (s *ReferenceIndex) Visit(ctx context.Context, emit func(ReferenceOccurrence) error) error {
	return s.db.View(func(tx *badger.Txn) error {
		return visitReferences(ctx, tx, []byte(recordPrefix), emit)
	})
}

func visitReferences(ctx context.Context, tx *badger.Txn, prefix []byte, emit func(ReferenceOccurrence) error) error {
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	// A single-ID lookup usually visits zero or one record. Avoid prefetching
	// the next unrelated IDs on every insertion into a streaming index.
	opts.PrefetchValues = len(prefix) == len(recordPrefix)
	it := tx.NewIterator(opts)
	defer it.Close()
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := decodeOccurrence(it.Item())
		if err != nil {
			return err
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *ReferenceIndex) BuildURIIndex(ctx context.Context) error {
	batch := s.Batch()
	defer batch.Cancel()
	err := s.Visit(ctx, func(row ReferenceOccurrence) error {
		if !row.PayloadType() || row.URI == "" || row.Date == "" {
			return nil
		}
		key := occurrenceKey(row.ReferenceRecord, row.ReferenceLocation)
		return batch.Set(append(referenceKey(uriPrefix, row.URI+" "+row.Date), key...), nil)
	})
	if err != nil {
		return err
	}
	return batch.Flush()
}

// VisitID visits every occurrence of an exact record ID.
func (s *ReferenceIndex) VisitID(ctx context.Context, id string, emit func(ReferenceOccurrence) error) error {
	return s.db.View(func(tx *badger.Txn) error {
		return visitReferences(ctx, tx, referenceKey(recordPrefix, id), func(row ReferenceOccurrence) error {
			if row.ID == id {
				return emit(row)
			}
			return nil
		})
	})
}

func (s *ReferenceIndex) ByID(ctx context.Context, id string) (row ReferenceOccurrence, found, conflict bool, err error) {
	err = s.VisitID(ctx, id, func(candidate ReferenceOccurrence) error {
		if !found {
			row, found = candidate, true
		} else if row.ReferenceRecord != candidate.ReferenceRecord {
			conflict = true
		}
		return nil
	})
	return
}

func (s *ReferenceIndex) ByURI(ctx context.Context, uri, date string) (row ReferenceOccurrence, found, conflict bool, err error) {
	err = s.VisitURI(ctx, uri, date, func(candidate ReferenceOccurrence) error {
		if !found {
			row, found = candidate, true
		} else if row.ReferenceRecord != candidate.ReferenceRecord {
			conflict = true
		}
		return nil
	})
	return
}

func (s *ReferenceIndex) VisitURI(ctx context.Context, uri, date string, emit func(ReferenceOccurrence) error) error {
	return s.db.View(func(tx *badger.Txn) error {
		prefix := referenceKey(uriPrefix, uri+" "+date)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			item, err := tx.Get(it.Item().Key()[len(prefix):])
			if err != nil {
				return err
			}
			candidate, err := decodeOccurrence(item)
			if err != nil {
				return err
			}
			if candidate.URI == uri && candidate.Date == date {
				if err := emit(candidate); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *ReferenceIndex) MarkMissing(identity string) (added bool, err error) {
	key := referenceKey("m/", identity)
	err = s.db.Update(func(tx *badger.Txn) error {
		_, err := tx.Get(key)
		if errors.Is(err, badger.ErrKeyNotFound) {
			added = true
			return tx.Set(key, nil)
		}
		return err
	})
	return
}

// ReferenceFramingError identifies header-only warnings that compromise physical coverage.
func ReferenceFramingError(rec gowarc.Record) error {
	if _, _, ok := rec.PhysicalRange(); !ok {
		return errors.New("reference requires a physical record position")
	}
	for _, warning := range rec.Validation {
		if field, ok := errors.AsType[*gowarc.HeaderFieldError](warning); ok {
			if field.FieldName == gowarc.ContentLength {
				return warning
			}
		} else if strings.Contains(warning.Error(), "end of record marker") {
			// Header-only reads can report delimiter defects as untyped warnings.
			return warning
		}
	}
	return nil
}

// ReferenceError describes an unresolved chain with readable inventory entries.
type ReferenceError string

func (e ReferenceError) Error() string { return string(e) }

// MissingReference identifies the missing target and the number of links visited.
type MissingReference struct {
	Identity string
	Depth    int
}

func (e *MissingReference) Error() string { return "missing revisit target" }

func (row ReferenceOccurrence) sameLocation(other ReferenceOccurrence) bool {
	return row.ReferenceLocation == other.ReferenceLocation
}

func (row ReferenceOccurrence) matches(target ReferenceOccurrence) bool {
	return (row.TargetURI == "" || row.TargetURI == target.URI) && (row.TargetDate == "" || row.TargetDate == target.Date)
}

func (row ReferenceOccurrence) link() chainLink {
	return chainLink{revisit: row.Type == gowarc.Revisit, payload: row.PayloadType(),
		segmented: row.Segmented, truncated: row.Truncated, profile: row.Profile, issue: row.Issue}
}

// Resolve follows an exact revisit chain and returns the captures in source-to-donor order.
func (s *ReferenceIndex) Resolve(ctx context.Context, row ReferenceOccurrence) ([]ReferenceOccurrence, error) {
	return s.ResolveWithEvidence(ctx, row, nil)
}

// ResolveWithEvidence lets verified scans measure ambiguous URI/date candidates.
// The loader supplies an owned record only when a digest can disambiguate them.
func (s *ReferenceIndex) ResolveWithEvidence(ctx context.Context, row ReferenceOccurrence, load func(ReferenceOccurrence) (gowarc.WarcRecord, error)) ([]ReferenceOccurrence, error) {
	return followChain(ctx, row, func(row ReferenceOccurrence, depth int) (ReferenceOccurrence, error) {
		var target ReferenceOccurrence
		var found, conflict bool
		var err error
		identity := row.TargetID
		if identity != "" {
			target, found, conflict, err = s.ByID(ctx, row.TargetID)
		} else if row.NeedsURI() {
			identity = row.TargetURI + " " + row.TargetDate
			if load != nil && row.Digest != "" {
				selected, err := selectTarget(func(accept func(*ReferenceOccurrence) error) error {
					return s.VisitURI(ctx, row.TargetURI, row.TargetDate, func(candidate ReferenceOccurrence) error { return accept(&candidate) })
				}, func(candidate *ReferenceOccurrence) (string, bool, error) {
					return candidate.measureTarget(row.Digest, load)
				})
				if err != nil {
					return target, err
				}
				if selected != nil {
					return *selected, nil
				}
			} else {
				target, found, conflict, err = s.ByURI(ctx, row.TargetURI, row.TargetDate)
			}
		} else {
			return target, ReferenceError("revisit lacks an explicit ID or exact URI and date")
		}
		if err != nil {
			return target, err
		}
		if conflict {
			return target, ReferenceError("ambiguous revisit target")
		}
		if !found {
			return target, &MissingReference{Depth: depth, Identity: identity}
		}
		return target, nil
	})
}

func (row ReferenceOccurrence) measureTarget(label string, load func(ReferenceOccurrence) (gowarc.WarcRecord, error)) (_ string, _ bool, err error) {
	wr, err := load(row)
	if err != nil {
		return "", false, err
	}
	defer func() { err = errors.Join(err, wr.Close()) }()
	if err := wr.Block().Cache(); err != nil {
		return "", false, err
	}
	evidence, err := measureRecord(wr)
	if err != nil {
		return "", false, err
	}
	// Redupe collapses identical occurrences before building the URI index.
	return row.ID, evidence.matchesTarget(label, row.Type == gowarc.Revisit), nil
}
