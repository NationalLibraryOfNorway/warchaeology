// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v4"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/storagecodec"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
)

// Store holds the inventory of record occurrences and its lookup indexes.
type Store struct {
	db              *badger.DB
	measureEvidence bool
}

type ScanMode int

const (
	CaptureMetadata ScanMode = iota
	AuditEvidence
)

// Open opens the inventory database. Scanning is a separate operation.
func Open(options badger.Options, mode ScanMode) (*Store, error) {
	db, err := badger.Open(options)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, measureEvidence: mode == AuditEvidence}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Put(key string, value any) error {
	var data []byte
	var err error
	if e, ok := value.(*Entry); ok {
		data, err = encodeEntry(e)
	} else {
		data, err = json.Marshal(value)
	}
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte(key), data) })
}

// PutIfAbsent registers the first acknowledged donor for a period.
func (s *Store) PutIfAbsent(key string, value any) error {
	return s.db.Update(func(tx *badger.Txn) error {
		if _, err := tx.Get([]byte(key)); !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return tx.Set([]byte(key), data)
	})
}

func (s *Store) Get(key string, value any) error {
	return s.db.View(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte(key))
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error {
			if e, ok := value.(*Entry); ok {
				return DecodeEntry(data, e)
			}
			return json.Unmarshal(data, value)
		})
	})
}

func (s *Store) VisitPrefix(prefix string, visit func([]byte) error) error {
	return s.db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
			if err := it.Item().Value(visit); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) Entry(ref string) (*Entry, error) {
	e := &Entry{}
	err := s.Get("x/record/"+HashString(ref), e)
	return e, err
}

// Keep existing inventory keys readable. Wide URLs use a fixed-size lookup prefix.
func urlLookupPrefix(key string) string {
	const suffixBytes = len("x/lookup-url/") + 1 + len("20060102150405.000000000") + 1 + 64
	if len(key) > 65000-suffixBytes {
		return "x/lookup-wide/" + HashString(key) + " "
	}
	return "x/lookup-url/" + key + " "
}

// saveEntry stores one occurrence and both lookup references together.
func (s *Store) saveEntry(ctx context.Context, e *Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := encodeEntry(e)
	if err != nil {
		return err
	}
	c := e.Capture
	ref := HashString(c.GetRef())
	urlKey := urlLookupPrefix(c.GetSsu()) + timestamp.FormatNano(c.GetSts().AsTime()) + " " + ref
	idKey := "x/lookup-id/" + HashString(c.GetRid()) + "/" + ref
	return s.db.Update(func(tx *badger.Txn) error {
		if err := tx.Set([]byte("x/record/"+ref), data); err != nil {
			return err
		}
		if err := tx.Set([]byte(urlKey), []byte(ref)); err != nil {
			return err
		}
		return tx.Set([]byte(idKey), []byte(ref))
	})
}

func (s *Store) entriesByPrefix(ctx context.Context, prefix string, emit func(*Entry) error) error {
	return s.VisitPrefix(prefix, func(ref []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var e Entry
		if err := s.Get("x/record/"+string(ref), &e); err != nil {
			return err
		}
		return emit(&e)
	})
}

func (s *Store) EntriesByID(ctx context.Context, id string, emit func(*Entry) error) error {
	return s.entriesByPrefix(ctx, "x/lookup-id/"+HashString(id)+"/", emit)
}

// The JSON envelope is planning metadata; the capture itself uses the shared
// protobuf codec. No second catalogue contains a duplicate capture value.
type storedEntry struct {
	Capture  []byte `json:"capture"`
	Key      string `json:"key"`
	Metadata *Entry `json:"metadata"`
}

func encodeEntry(e *Entry) ([]byte, error) {
	b, err := storagecodec.Encode(e.Capture)
	if err != nil {
		return nil, err
	}
	metadata := *e
	metadata.Capture = nil
	return json.Marshal(storedEntry{b, e.Capture.GetSsu(), &metadata})
}

func DecodeEntry(b []byte, e *Entry) error {
	var stored storedEntry
	if err := json.Unmarshal(b, &stored); err != nil {
		return err
	}
	if stored.Metadata == nil {
		return fmt.Errorf("invalid inventory entry")
	}
	*e = *stored.Metadata
	var err error
	e.Capture, err = storagecodec.Decode(stored.Capture, stored.Key)
	return err
}

var ErrConflictingID = errors.New("conflicting record ID")

func (s *Store) ByID(ctx context.Context, id string) (*Entry, error) {
	var found *Entry
	err := s.EntriesByID(ctx, id, func(e *Entry) error {
		if found != nil && e.Fingerprint != found.Fingerprint {
			return ErrConflictingID
		}
		found = e
		return nil
	})
	return found, err
}

func (s *Store) VisitEntries(fn func(*Entry) error) error {
	return s.VisitPrefix("x/record/", func(data []byte) error {
		var e Entry
		if err := DecodeEntry(data, &e); err != nil {
			return err
		}
		return fn(&e)
	})
}
