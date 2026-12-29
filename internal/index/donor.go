// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/storagecodec"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func marshalDonor(r *gowarc.RevisitRef) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("missing donor")
	}
	t, e := time.Parse(time.RFC3339Nano, r.TargetDate)
	if e != nil {
		return nil, e
	}
	return storagecodec.Encode(&cdx.Capture{Rid: r.TargetRecordId, Uri: r.TargetUri, Mct: r.Profile, Sts: timestamppb.New(t)})
}
func unmarshalDonor(b []byte) (*gowarc.RevisitRef, error) {
	c, e := storagecodec.Decode(b, "")
	if e != nil {
		return nil, e
	}
	return &gowarc.RevisitRef{
		TargetRecordId: c.GetRid(),
		TargetUri:      c.GetUri(),
		Profile:        c.GetMct(),
		TargetDate:     timestamp.FormatRFC3339(c.GetSts().AsTime()),
	}, nil
}
func digestKey(key string) []byte { return append([]byte("d/"), storagecodec.Digest(key)...) }

func (idx *DigestIndex) BeginOutputRun() error {
	return idx.db.Update(func(tx *badger.Txn) error {
		if _, e := tx.Get([]byte("!pending-output")); e == nil {
			return fmt.Errorf("unfinished dedup output; use a fresh index and reprocess inputs into a fresh output directory")
		} else if e != badger.ErrKeyNotFound {
			return e
		}
		return tx.Set([]byte("!pending-output"), []byte{1})
	})
}
func (idx *DigestIndex) CommitOutputRun() error {
	return idx.db.Update(func(tx *badger.Txn) error { return tx.Delete([]byte("!pending-output")) })
}
