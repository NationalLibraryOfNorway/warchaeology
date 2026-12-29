// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func OpenRecoveryInventory(dir string, verifyPayloads bool, concurrency int) (*Run, error) {
	if verifyPayloads {
		return Open(dir)
	}
	if concurrency < 1 {
		return nil, errors.New("--concurrency must be at least 1")
	}
	index, err := inventory.OpenReferenceIndex(dir)
	if err != nil {
		return nil, err
	}
	run := &Run{Inventory: index.Store, sources: make(map[string]*referenceFile), concurrency: concurrency}
	run.headers = &referenceAudit{
		index:    index,
		recovery: true,
		summary:  Summary{Mode: "recovery", Complete: true, Counts: make(map[string]int)},
		emit:     run.storeFinding,
	}
	return run, nil
}

func (a *Run) BuildURIIndex(ctx context.Context) error {
	if a.headers == nil {
		return nil
	}
	return a.headers.index.BuildURIIndex(ctx)
}

func (a *Run) NeedsURI() bool { return a.headers != nil && a.headers.needsURI }

func (a *Run) LocalFile(e *inventory.Entry) (string, error) {
	source := e.Capture.GetSource()
	if a.headers != nil {
		return a.sources[source].relative, nil
	}
	var rel string
	err := a.Inventory.Get("x/local/"+inventory.HashString(source), &rel)
	return rel, err
}

func (a *Run) CheckFile(path string, info fs.FileInfo) error {
	locator, err := filewalker.MemberLocator(nil, path)
	if err != nil {
		return err
	}
	return a.checkSource(locator, info)
}

func (a *Run) checkSource(path string, info fs.FileInfo) error {
	if a.headers == nil {
		return a.Inventory.CheckSource(path, info)
	}
	source := a.sources[path]
	if source == nil || source.info == nil {
		return fmt.Errorf("source was not inventoried: %s", path)
	}
	before := source.info
	if !os.SameFile(before, info) || before.Size() != info.Size() || !before.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("source changed: %s", source.path)
	}
	return nil
}

func (a *Run) CheckSources(ctx context.Context) error {
	if a.headers == nil {
		return a.Inventory.CheckSources(ctx)
	}
	for locator, source := range a.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Stat(source.path)
		if err != nil {
			return err
		}
		if err := a.checkSource(locator, info); err != nil {
			return err
		}
	}
	return nil
}

func (a *Run) referenceEntry(row inventory.ReferenceOccurrence) *inventory.Entry {
	file := a.headers.files[row.File]
	source := file.locator
	c := &cdx.Capture{
		Rid: row.ID, Srt: row.Type.String(), Uri: row.URI, Sts: referenceTime(row.Date),
		Roi: row.TargetID, Rou: row.TargetURI, Rod: referenceTime(row.TargetDate), Dig: row.Digest,
		Source: source, Filename: filepath.Base(file.path), Offset: row.Offset, Rle: row.Extent,
		Ref: fmt.Sprintf("warcfile:%s#%d", source, row.Offset),
	}
	return &inventory.Entry{Capture: c, Profile: row.Profile, Issue: row.Issue, Truncated: row.Truncated, Segmented: row.Segmented}
}

func referenceTime(s string) *timestamppb.Timestamp {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	return timestamppb.New(t)
}

func (a *Run) VisitEntries(ctx context.Context, emit func(*inventory.Entry) error) error {
	if a.headers == nil {
		return a.Inventory.VisitEntries(emit)
	}
	return a.headers.index.Visit(ctx, func(row inventory.ReferenceOccurrence) error {
		return emit(a.referenceEntry(row))
	})
}

func (a *Run) Measure(ctx context.Context, entry *inventory.Entry) error {
	if entry.Audit != nil {
		return nil
	}
	// Reuse evidence for full donors across all chains. Revisit evidence is
	// small and is retained only for the chain being checked.
	cache := entry.Capture.GetSrt() == "response" || entry.Capture.GetSrt() == "resource"
	key := "x/evidence/" + inventory.HashString(entry.Capture.GetRef())
	if cache {
		var measured inventory.Entry
		err := a.Inventory.Get(key, &measured)
		if err == nil {
			*entry = measured
			return nil
		}
		if !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
	}
	load := loader.FileStorageLoader{ValidateSource: func(_ context.Context, path, _ string, info fs.FileInfo) error {
		return a.checkSource(path, info)
	}}
	measured, err := inventory.ReadEvidence(ctx, entry, load)
	if err != nil {
		return fmt.Errorf("%s: %w", entry.Capture.GetRef(), err)
	}
	*entry = *measured
	if cache {
		return a.Inventory.Put(key, entry)
	}
	return nil
}

func (a *Run) ByID(ctx context.Context, id string) (*inventory.Entry, error) {
	if a.headers == nil {
		return a.Inventory.ByID(ctx, id)
	}
	var first *inventory.Entry
	err := a.VisitID(ctx, id, func(entry *inventory.Entry) error {
		if first == nil {
			first = entry
			return nil
		}
		if err := a.Measure(ctx, first); err != nil {
			return err
		}
		if err := a.Measure(ctx, entry); err != nil {
			return err
		}
		if first.Fingerprint != entry.Fingerprint {
			return inventory.ErrConflictingID
		}
		return nil
	})
	return first, err
}

func (a *Run) LookupTarget(ctx context.Context, c *cdx.Capture) (*inventory.Entry, error) {
	if a.headers == nil {
		return a.Inventory.LookupTarget(ctx, c)
	}
	if c.GetRoi() != "" {
		return a.ByID(ctx, c.GetRoi())
	}
	if c.GetRou() == "" || c.GetRod() == nil {
		return nil, errors.New("revisit lacks an explicit ID or exact URI and date")
	}
	return inventory.SelectTarget(c.GetDig(), func(accept func(*inventory.Entry) error) error {
		return a.headers.index.VisitURI(ctx, c.GetRou(), c.GetRod().AsTime().UTC().Format(time.RFC3339Nano), func(row inventory.ReferenceOccurrence) error {
			return accept(a.referenceEntry(row))
		})
	}, func(entry *inventory.Entry) error { return a.Measure(ctx, entry) })
}

func (a *Run) Resolve(ctx context.Context, e, backup *inventory.Entry) (*inventory.Entry, []*inventory.Entry, error) {
	return inventory.ResolveChain(ctx, e, backup, a.LookupTarget)
}

func (a *Run) MeasureChain(ctx context.Context, e *inventory.Entry, chain []*inventory.Entry) error {
	for _, link := range append([]*inventory.Entry{e}, chain...) {
		// Backup evidence is measured by the backup inventory before resolution.
		if err := a.Measure(ctx, link); err != nil {
			return err
		}
	}
	return nil
}

func (a *Run) VisitID(ctx context.Context, id string, emit func(*inventory.Entry) error) error {
	if a.headers == nil {
		return a.Inventory.EntriesByID(ctx, id, emit)
	}
	return a.headers.index.VisitID(ctx, id, func(row inventory.ReferenceOccurrence) error {
		return emit(a.referenceEntry(row))
	})
}

func (a *Run) VisitFiles(ctx context.Context, root string, emit func(path, rel string) error) error {
	if a.headers != nil {
		for _, file := range a.headers.files {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(file.path, file.relative); err != nil {
				return err
			}
		}
		return nil
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !IsWARCPath(path) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return emit(path, rel)
	})
}
