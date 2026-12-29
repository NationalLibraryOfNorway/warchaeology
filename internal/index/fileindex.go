// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/badgeropts"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
)

type FileIndex struct {
	dir       string
	db        *badger.DB
	keepIndex bool
	keyPrefix string
}

func NewFileIndex(indexDir string, keepIndex, newIndex bool) (*FileIndex, error) {
	dir := filepath.Join(indexDir, "file-index")

	db, err := badger.Open(badgeropts.DefaultOptions(dir).WithLoggingLevel(badger.WARNING))
	if err != nil {
		return nil, err
	}

	idx := &FileIndex{
		dir:       dir,
		db:        db,
		keepIndex: keepIndex,
	}

	if newIndex {
		if err = db.DropAll(); err != nil {
			return nil, errors.Join(err, idx.Close())
		}
	}

	return idx, nil
}

// SetValidationProfile restricts cache hits to the validation settings used
// to compute the stored statistics. Configure it before submitting workers.
func (idx *FileIndex) SetValidationProfile(profile string) {
	digest := sha256.Sum256([]byte(profile))
	idx.keyPrefix = fmt.Sprintf("\x00validate-v1/%x/", digest)
}

func (idx *FileIndex) GetFileStats(key string) (stat.Result, error) {
	return idx.GetVersionedFileStats(key, nil)
}

// GetVersionedFileStats treats a missing or different source version as a cache miss.
func (idx *FileIndex) GetVersionedFileStats(key string, version []byte) (result stat.Result, err error) {
	result, _, err = idx.readFileStats(key, version, false)
	return result, err
}

// GetFileStatsWithVersion reads the result and its optional version in one transaction.
func (idx *FileIndex) GetFileStatsWithVersion(key string) (stat.Result, []byte, error) {
	return idx.readFileStats(key, nil, true)
}

func (idx *FileIndex) readFileStats(key string, version []byte, includeVersion bool) (result stat.Result, storedVersion []byte, err error) {
	err = runWithConflictRetry(func() error {
		return idx.db.View(func(txn *badger.Txn) error {
			if version != nil {
				item, err := txn.Get(idx.versionKey(key))
				if err != nil {
					return err
				}
				if err := item.Value(func(stored []byte) error {
					if !bytes.Equal(stored, version) {
						return badger.ErrKeyNotFound
					}
					return nil
				}); err != nil {
					return err
				}
			}
			item, err := txn.Get([]byte(idx.keyPrefix + key))
			if err != nil {
				return err
			}
			if includeVersion {
				versionItem, err := txn.Get(idx.versionKey(key))
				if err == nil {
					storedVersion, err = versionItem.ValueCopy(nil)
				}
				if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
					return err
				}
			}
			return item.Value(func(val []byte) error {
				result = stat.NewResult(key)
				return result.UnmarshalBinary(val)
			})
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		err = nil
	}
	return
}

func (idx *FileIndex) SaveFileStats(key string, result stat.Result) error {
	return idx.SaveVersionedFileStats(key, result, nil)
}

// HasProcessedRecords reports whether any checkpoint recorded a nonempty input.
func (idx *FileIndex) HasProcessedRecords() (bool, error) {
	found := false
	err := idx.db.View(func(txn *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.Prefix = []byte(idx.keyPrefix)
		iter := txn.NewIterator(options)
		defer iter.Close()
		for iter.Rewind(); iter.Valid(); iter.Next() {
			item := iter.Item()
			if idx.keyPrefix == "" && item.Key()[0] == 0 {
				continue // Metadata keys are outside the file path namespace.
			}
			result := stat.NewResult("")
			if err := item.Value(result.UnmarshalBinary); err != nil {
				return err
			}
			if result.Records() > 0 {
				found = true
				break
			}
		}
		return nil
	})
	return found, err
}

func (idx *FileIndex) versionKey(key string) []byte {
	return []byte("\x00source-version/" + idx.keyPrefix + key)
}

// SaveVersionedFileStats persists the source version and result in one transaction.
func (idx *FileIndex) SaveVersionedFileStats(key string, result stat.Result, version []byte) error {
	err := runWithConflictRetry(func() error {
		return idx.db.Update(func(txn *badger.Txn) error {
			if result == nil || version == nil {
				if err := txn.Delete(idx.versionKey(key)); err != nil {
					return err
				}
			} else if err := txn.Set(idx.versionKey(key), version); err != nil {
				return err
			}
			if result == nil {
				return txn.Delete([]byte(idx.keyPrefix + key))
			}
			val, err := result.MarshalBinary()
			if err != nil {
				return err
			}
			return txn.Set([]byte(idx.keyPrefix+key), val)
		})
	})
	return err
}

func (idx *FileIndex) Sync() error { return idx.db.Sync() }

func (idx *FileIndex) Close() error {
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
