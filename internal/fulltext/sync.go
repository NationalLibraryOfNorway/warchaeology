// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package fulltext

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
)

type Status struct {
	Running bool      `json:"running"`
	Indexed int       `json:"indexed"`
	Error   string    `json:"error,omitempty"`
	Updated time.Time `json:"updated"`
}

// Synchronizer snapshots only candidate metadata to disk, releases the capture
// publication lock, then reads archive payloads. The saved revision advances
// only after successful indexing and removal of obsolete documents.
type Synchronizer struct {
	Index  *Index
	DB     *cdxstore.DB
	mu     sync.Mutex
	status Status
	runMu  sync.Mutex
	// A partial run retries failed WARCs or whole packages (page associations
	// span members). Reuse its run ID so final cleanup retains completed work.
	retryRevision, retryRun string
	pending                 map[string]bool
}

func (s *Synchronizer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Synchronizer) Sync(ctx context.Context, force bool) (err error) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if force {
		// Clear the completed revision before staging so a restart retries a failed rebuild.
		if err := s.Index.index.DeleteInternal([]byte("revision")); err != nil {
			return err
		}
		s.pending = nil
	}
	revision, err := s.DB.TextRevision(ctx)
	if err != nil {
		return err
	}
	// A version prefix also backfills databases created before revision tracking.
	revision = "text-v5:" + revision
	previous, err := s.Index.index.GetInternal([]byte("revision"))
	if err != nil {
		return err
	}
	if revision != s.retryRevision {
		s.pending = nil
	}
	if s.pending == nil && string(previous) == revision {
		return nil
	}
	s.mu.Lock()
	s.status = Status{Running: true}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.status.Running = false
		s.status.Updated = time.Now()
		if err != nil {
			s.status.Error = err.Error()
		}
	}()
	spool, err := os.CreateTemp("", "warc-text-*.jsonl")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(spool.Name())) }()
	defer func() { err = errors.Join(err, spool.Close()) }()
	packages, members, err := s.packageSources(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "warc-text-stage-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	stage, err := cdxstore.OpenCaptureStage(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.Close()) }()
	if err = s.stageCandidates(ctx, members, spool, stage); err != nil {
		return err
	}
	run := s.retryRun
	if s.pending == nil {
		run = uuid.NewV7().String()
	}
	if err = s.indexCandidates(ctx, revision, run, packages, stage, spool); err != nil {
		return err
	}
	if err = s.removeOldDocuments(ctx, run); err != nil {
		return err
	}
	if err := s.Index.index.SetInternal([]byte("revision"), []byte(revision)); err != nil {
		return err
	}
	s.pending = nil
	return nil
}

func (s *Synchronizer) packageSources(ctx context.Context) ([]cdxstore.PackageInfo, map[string]string, error) {
	var packages []cdxstore.PackageInfo
	members := map[string]string{}
	err := s.DB.ListPackages(ctx, func(p cdxstore.PackageInfo) error {
		if p.Fingerprint != "" {
			p.Manifest = nil
			p.Children = nil
			packages = append(packages, p)
			for _, source := range p.Sources {
				members[source] = p.Locator
			}
		}
		return nil
	})
	return packages, members, err
}

func (s *Synchronizer) stageCandidates(ctx context.Context, members map[string]string, spool *os.File, stage *cdxstore.CaptureStage) error {
	enc := jsontext.NewEncoder(spool)
	err := s.DB.Scan(ctx, "", "", func(c *cdx.Capture) error {
		if !plainText(c.GetMct()) || c.GetRef() == "" {
			return nil
		}
		source := c.GetSource()
		pkg := members[source]
		if pkg != "" {
			source = pkg
		}
		if s.pending != nil && !s.pending[source] && !s.pending[c.GetRef()] {
			return nil
		}
		if pkg != "" {
			return stage.WriteCapture(ctx, c)
		}
		return json.MarshalEncode(enc, c)
	})
	if err != nil {
		return err
	}
	if _, err = spool.Seek(0, 0); err != nil {
		return err
	}
	return stage.Flush(ctx)
}

func (s *Synchronizer) indexCandidates(ctx context.Context, revision, run string, packages []cdxstore.PackageInfo, stage *cdxstore.CaptureStage, spool io.Reader) error {
	failed := map[string]bool{}
	dec := jsontext.NewDecoder(spool)
	batch := documentBatch{syncer: s, docs: make([]Document, 0, 64)}
	emit := func(doc Document) error { return batch.add(ctx, doc) }
	var firstArchiveError error
	archiveErrors := 0
	reportArchiveError := func(location string, cause error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if firstArchiveError == nil {
			firstArchiveError = fmt.Errorf("%s: %w", location, cause)
		}
		archiveErrors++
		return nil
	}
	records := loader.FileStorageLoader{ValidateSource: s.DB.ValidateArchiveSource}
	extract := func(c *cdx.Capture, meta *packagePages, source string) error {
		doc, e := Extract(loader.WithCapture(ctx, c), records, c, 16<<20)
		if errors.Is(e, errNoTextResource) {
			return nil
		}
		if e != nil {
			if meta == nil && !errors.Is(e, os.ErrNotExist) {
				failed[c.GetRef()] = true
			} else {
				failed[source] = true
			}
			return reportArchiveError(c.GetRef(), e)
		}
		associate(doc, meta)
		doc.SyncRun = run
		return emit(*doc)
	}
	for _, p := range packages {
		if s.pending != nil && !s.pending[p.Locator] {
			continue
		}
		meta := &packagePages{id: idFor(p.Locator), fingerprint: p.Fingerprint, pages: map[string][]*page{}}
		if e := readPackagePages(ctx, p, meta); e != nil {
			failed[p.Locator] = true
			if err := reportArchiveError(p.Locator, e); err != nil {
				return err
			}
			meta.pages = nil
		}
		for _, source := range p.Sources {
			if e := stage.ScanSource(ctx, source, func(c *cdx.Capture) error { return extract(c, meta, p.Locator) }); e != nil {
				return e
			}
		}
		// Only emit unmatched pages once every capture has been associated.
		if failed[p.Locator] {
			continue
		}
		if err := inlineDocuments(meta, run, emit); err != nil {
			return err
		}
	}
	for {
		var c cdx.Capture
		err := json.UnmarshalDecode(dec, &c)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err = extract(&c, nil, c.GetSource()); err != nil {
			return err
		}
	}

	if err := batch.flush(ctx); err != nil {
		return err
	}
	if firstArchiveError != nil {
		s.retryRevision, s.retryRun, s.pending = revision, run, failed
		return fmt.Errorf("could not index all archive text (%d archive errors): %w", archiveErrors, firstArchiveError)
	}
	return nil
}

type documentBatch struct {
	syncer    *Synchronizer
	docs      []Document
	textBytes int
}

func (b *documentBatch) add(ctx context.Context, doc Document) error {
	if len(b.docs) > 0 && b.textBytes+len(doc.Text) > 16<<20 {
		if err := b.flush(ctx); err != nil {
			return err
		}
	}
	b.docs = append(b.docs, doc)
	b.textBytes += len(doc.Text)
	if len(b.docs) == cap(b.docs) {
		return b.flush(ctx)
	}
	return nil
}

func (b *documentBatch) flush(ctx context.Context) error {
	if len(b.docs) == 0 {
		return nil
	}
	if err := b.syncer.Index.Publish(ctx, b.docs, nil); err != nil {
		return err
	}
	b.syncer.mu.Lock()
	b.syncer.status.Indexed += len(b.docs)
	b.syncer.mu.Unlock()
	clear(b.docs)
	b.docs = b.docs[:0]
	b.textBytes = 0
	return nil
}

func (s *Synchronizer) removeOldDocuments(ctx context.Context, run string) error {
	// Use repeated first pages: deleting a page shifts later matches forward.
	old := bleve.NewBooleanQuery()
	all := bleve.NewMatchAllQuery()
	current := bleve.NewTermQuery(run)
	current.SetField("syncRun")
	old.AddMust(all)
	old.AddMustNot(current)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, e := s.Index.index.SearchInContext(ctx, bleve.NewSearchRequestOptions(old, 128, 0, false))
		if e != nil {
			return e
		}
		if len(result.Hits) == 0 {
			return nil
		}
		ids := make([]string, 0, len(result.Hits))
		for _, h := range result.Hits {
			ids = append(ids, h.ID)
		}
		if err := s.Index.Publish(ctx, nil, ids); err != nil {
			return err
		}
	}
}

// hitIdentity contains the stored fields used to match a search hit to its catalogue entry.
type hitIdentity struct {
	uri, key, ref, generation, packageID string
}

// identityOf decodes Bleve's stored fields. Older hits may omit the capture key,
// but a non-string identity field cannot safely identify a catalogue entry.
func identityOf(hit *search.DocumentMatch) (hitIdentity, bool) {
	valid := true
	field := func(name string) string {
		value, present := hit.Fields[name]
		s, ok := value.(string)
		if present && !ok {
			valid = false
		}
		return s
	}
	id := hitIdentity{
		uri:        field("captureURI"),
		key:        field("captureKey"),
		ref:        field("ref"),
		generation: field("generation"),
		packageID:  field(packageField),
	}
	return id, valid
}

// Visible suppresses obsolete hits while a replacement or deletion is pending.
func (s *Synchronizer) Visible(ctx context.Context, hit *search.DocumentMatch) bool {
	id, ok := identityOf(hit)
	if !ok {
		return false
	}
	if id.uri == "" && strings.HasPrefix(id.ref, "page:") {
		found := false
		err := s.DB.ListPackages(ctx, func(p cdxstore.PackageInfo) error {
			if p.SourceFingerprint != "" && idFor(p.Locator) == id.packageID && p.Fingerprint == id.generation {
				found = true
			}
			return nil
		})
		return err == nil && found
	}
	if id.uri == "" || id.ref == "" {
		return false
	}
	key := id.key
	if key == "" {
		key = cdx.CanonicalKey(id.uri)
	}
	key += " "
	found := false
	err := s.DB.Scan(ctx, key, key+"\xff", func(c *cdx.Capture) error {
		if c.GetRef() == id.ref && c.GetGeneration() == id.generation {
			found = true
		}
		return nil
	})
	return err == nil && found
}
