// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestConcurrentDonorClaims(t *testing.T) {
	idx, err := NewDigestIndex(t.TempDir(), false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)

	const workers = 16
	const date = "2020-01-01T00:00:00.123456789Z"
	start := make(chan struct{})
	owners := make(chan string, workers)
	references := make(chan string, workers)
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			id := fmt.Sprintf("urn:uuid:%d", worker)
			ref := &gowarc.RevisitRef{TargetRecordId: id, TargetDate: date}
			<-start
			got, err := idx.ClaimDonor("same-digest", ref)
			if err != nil {
				t.Error(err)
				return
			}
			if got == nil {
				owners <- id
			} else {
				references <- got.TargetRecordId
				if got.TargetDate != date {
					t.Errorf("donor timestamp = %q, want %q", got.TargetDate, date)
				}
			}

			if got, err := idx.ClaimDonor(id, ref); err != nil || got != nil {
				t.Errorf("independent claim %q = %v, %v", id, got, err)
			}
		})
	}
	close(start)
	wg.Wait()
	close(owners)
	close(references)
	if len(owners) != 1 || len(references) != workers-1 {
		t.Fatalf("got %d owners and %d references", len(owners), len(references))
	}
	owner := <-owners
	for id := range references {
		if id != owner {
			t.Errorf("reference = %q, want %q", id, owner)
		}
	}
}

func TestDonorConflictRetryExhaustion(t *testing.T) {
	attempts := 0
	err := runWithConflictRetry(func() error {
		attempts++
		return badger.ErrConflict
	})
	if !errors.Is(err, badger.ErrConflict) || attempts != maxConflictRetries {
		t.Fatalf("got %v after %d attempts, want conflict after %d attempts", err, attempts, maxConflictRetries)
	}
}

func TestUnpublishedDonorRunRefusesRestart(t *testing.T) {
	dir := t.TempDir()
	idx, e := NewDigestIndex(dir, true, true)
	if e != nil {
		t.Fatal(e)
	}
	if e = idx.BeginOutputRun(); e != nil {
		t.Fatal(e)
	}
	if e = idx.Close(); e != nil {
		t.Fatal(e)
	}
	if idx, e = NewDigestIndex(dir, true, false); e == nil {
		_ = idx.Close()
		t.Fatal("unpublished output reused")
	}
	idx, e = NewDigestIndex(dir, true, true)
	if e != nil {
		t.Fatal(e)
	}
	if e = idx.BeginOutputRun(); e != nil {
		t.Fatal(e)
	}
	ref := &gowarc.RevisitRef{TargetRecordId: "urn:uuid:original", TargetDate: "2020-01-01T00:00:00Z"}
	if got, err := idx.ClaimDonor("completed-digest", ref); err != nil || got != nil {
		t.Fatalf("initial claim = %v, %v", got, err)
	}
	if e = idx.CommitOutputRun(); e != nil {
		t.Fatal(e)
	}
	testcheck.Close(t, idx)
	idx, e = NewDigestIndex(dir, true, false)
	if e != nil {
		t.Fatal(e)
	}
	defer testcheck.Close(t, idx)
	if got, err := idx.ClaimDonor("completed-digest", ref); err != nil || got == nil || got.TargetRecordId != ref.TargetRecordId {
		t.Fatalf("retained donor = %v, %v", got, err)
	}
}

func TestRejectLegacyCheckpointFormat(t *testing.T) {
	dir := t.TempDir()
	idx, err := NewDigestIndex(dir, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("!format"), []byte("dedup-v3")) }); err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if idx, err := NewDigestIndex(dir, true, false); err == nil {
		_ = idx.Close()
		t.Fatal("accepted old donor index")
	} else if !strings.Contains(err.Error(), "fresh") {
		t.Fatal(err)
	}
}
