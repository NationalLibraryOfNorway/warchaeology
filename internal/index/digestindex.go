// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/badgeropts"
)

const donorFormat = "dedup-v5-gowarc5"

type DigestIndex struct {
	dir       string
	db        *badger.DB
	keepIndex bool
}

func NewDigestIndex(indexDir string, keepIndex bool, newIndex bool) (*DigestIndex, error) {
	dir := filepath.Join(indexDir, "digest-index")

	db, err := badger.Open(badgeropts.DefaultOptions(dir).WithLoggingLevel(badger.WARNING).WithSyncWrites(true))
	if err != nil {
		if strings.Contains(err.Error(), "manifest has unsupported version") {
			return nil, fmt.Errorf("incompatible donor index; reprocess with fresh donor and processed-file indexes and a fresh output directory: %w", err)
		}
		return nil, err
	}

	idx := &DigestIndex{
		db:        db,
		dir:       dir,
		keepIndex: keepIndex,
	}

	if newIndex {
		if err = idx.db.DropAll(); err != nil {
			return nil, errors.Join(err, idx.Close())
		}
	}

	if err = db.Update(func(tx *badger.Txn) error {
		item, e := tx.Get([]byte("!format"))
		if e == nil {
			return item.Value(func(b []byte) error {
				if string(b) != donorFormat {
					return fmt.Errorf("incompatible donor index; reprocess with fresh donor and processed-file indexes and a fresh output directory")
				}
				return nil
			})
		}
		if e != badger.ErrKeyNotFound {
			return e
		}
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Rewind()
		if it.Valid() {
			return fmt.Errorf("legacy donor index; reprocess with fresh donor and processed-file indexes and a fresh output directory")
		}
		return tx.Set([]byte("!format"), []byte(donorFormat))
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = db.View(func(tx *badger.Txn) error {
		_, e := tx.Get([]byte("!pending-output"))
		if e == badger.ErrKeyNotFound {
			return nil
		}
		if e != nil {
			return e
		}
		return fmt.Errorf("unfinished dedup output; use a fresh index and output directory")
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return idx, nil
}

func (digestIndex *DigestIndex) GetDir() string {
	return digestIndex.dir
}

// ClaimDonor returns the existing donor or nil if the caller claimed the
// digest and must write the full record. Claims are visible immediately.
// A failed run must be discarded because other records may reference its claims.
func (idx *DigestIndex) ClaimDonor(key string, candidate *gowarc.RevisitRef) (*gowarc.RevisitRef, error) {
	value, err := marshalDonor(candidate)
	if err != nil {
		return nil, err
	}
	dbKey := digestKey(key)
	var existing *gowarc.RevisitRef
	err = runWithConflictRetry(func() error {
		existing = nil
		return idx.db.Update(func(txn *badger.Txn) error {
			item, err := txn.Get(dbKey)
			if err == badger.ErrKeyNotFound {
				return txn.Set(dbKey, value)
			}
			if err != nil {
				return err
			}
			return item.Value(func(value []byte) error {
				donor, err := unmarshalDonor(value)
				existing = donor
				return err
			})
		})
	})
	if err != nil {
		return nil, err
	}
	return existing, nil
}

func (idx *DigestIndex) Close() error {
	var err error
	if idx.db != nil {
		err = errors.Join(err, idx.db.Close())
		idx.db = nil
	}
	if !idx.keepIndex && idx.dir != "" {
		err = errors.Join(err, os.RemoveAll(idx.dir))
		idx.dir = ""
	}
	return err
}
