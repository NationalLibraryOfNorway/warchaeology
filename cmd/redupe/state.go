// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"encoding/json/v2"

	"github.com/dgraph-io/badger/v4"
)

func (o *RedupeOptions) putState(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return o.state.Update(func(tx *badger.Txn) error { return tx.Set([]byte(key), data) })
}

func (o *RedupeOptions) getState(key string, value any) error {
	return o.state.View(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte(key))
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error { return json.Unmarshal(data, value) })
	})
}
