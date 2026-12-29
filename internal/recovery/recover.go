// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package recovery

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/publication"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcdigest"
)

type Options struct {
	Root, Work, Destination, Originals string
	Backups                            []string
	VerifyPayloads                     bool
	Concurrency                        int
}

func Recover(ctx context.Context, o Options, surviving *audit.Run) (resultErr error) {
	p := &planner{run: surviving, verifyPayloads: o.VerifyPayloads, pending: make(map[string]bool), expected: make(map[location]expectation)}
	if err := surviving.Scan(ctx, o.Root); err != nil {
		return err
	}
	var originals, backups *audit.Run
	for _, source := range []struct {
		name   string
		roots  []string
		run    **audit.Run
		status string
	}{
		{"originals", []string{o.Originals}, &originals, "unreadable-originals"},
		{"backups", o.Backups, &backups, "unreadable-recovery-source"},
	} {
		if len(source.roots) == 0 || source.roots[0] == "" {
			continue
		}
		run, err := audit.OpenRecoveryInventory(filepath.Join(o.Work, source.name), o.VerifyPayloads, o.Concurrency)
		if err != nil {
			return err
		}
		*source.run = run
		defer func() { resultErr = errors.Join(resultErr, run.Close()) }()
		if err := run.Scan(ctx, source.roots...); err != nil {
			return err
		}
		if !run.Summary.Complete {
			surviving.Summary.Complete = false
			surviving.Failed = true
			if err := surviving.AddFinding(audit.Finding{Status: source.status, Detail: source.name + " scan incomplete"}); err != nil {
				return err
			}
		}
	}
	if !surviving.Summary.Complete {
		return nil
	}
	if backups != nil && surviving.NeedsURI() && !backups.NeedsURI() {
		if err := backups.BuildURIIndex(ctx); err != nil {
			return err
		}
	}
	err := surviving.Examine(ctx, originals, func(e *inventory.Entry, f audit.Finding, original *inventory.Entry) error {
		if !p.verifyPayloads && !f.Resolved() {
			p.pending[e.Capture.GetRid()] = true
		}
		return p.planRecovery(ctx, e, f, original, backups)
	})
	if err != nil {
		return err
	}
	if o.VerifyPayloads {
		for _, src := range []*audit.Run{surviving, backups} {
			if src != nil {
				if err := p.listCandidates(ctx, src); err != nil {
					return err
				}
			}
		}
	}

	stage, err := os.MkdirTemp(filepath.Dir(o.Destination), "."+filepath.Base(o.Destination)+".incomplete-")
	if err != nil {
		return err
	}
	surviving.Summary.Destination = stage
	keep := false
	defer func() {
		if !keep {
			resultErr = errors.Join(resultErr, os.RemoveAll(stage))
		}
	}()
	if err := surviving.VisitFiles(ctx, o.Root, func(path, rel string) error {
		return p.stageFile(ctx, path, rel, stage)
	}); err != nil {
		return err
	}
	if err := p.restoreDonors(ctx, stage); err != nil {
		return err
	}
	verified, err := audit.OpenRecoveryInventory(filepath.Join(o.Work, "verification"), o.VerifyPayloads, o.Concurrency)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, verified.Close()) }()
	if err := p.verify(ctx, stage, verified, originals); err != nil {
		return err
	}
	surviving.Summary.Verified = &verified.Summary
	surviving.Failed = verified.Failed
	if verified.Failed {
		if err := verified.Inventory.VisitPrefix("x/audit-finding/", func(data []byte) error {
			var f audit.Finding
			if err := json.Unmarshal(data, &f); err != nil {
				return err
			}
			if f.Resolved() {
				return nil
			}
			f.Status = "after-recovery-" + f.Status
			return surviving.AddFinding(f)
		}); err != nil {
			return err
		}
		keep = true
		return nil
	}
	for _, src := range []*audit.Run{surviving, originals, backups, verified} {
		if src != nil {
			if err := src.CheckSources(ctx); err != nil {
				return err
			}
		}
	}
	if err := publication.SyncDir(stage); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publication.Rename(stage, o.Destination, false); err != nil {
		return err
	}
	keep = true
	surviving.Summary.Destination = o.Destination
	return publication.SyncDir(filepath.Dir(o.Destination))
}

type planner struct {
	run            *audit.Run
	verifyPayloads bool
	pending        map[string]bool
	expected       map[location]expectation
}

type location struct {
	source string
	offset int64
}

func position(e *inventory.Entry) location {
	return location{e.Capture.GetSource(), e.Capture.GetOffset()}
}

type expectation struct {
	File                         string
	ID, URI, Date, Type          string
	Fingerprint, Header, Payload string
}

func expect(e *inventory.Entry) expectation {
	c := e.Capture
	return expectation{ID: c.GetRid(), URI: c.GetUri(), Date: c.GetSts().AsTime().String(), Type: c.GetSrt()}
}

func (want expectation) matches(e *inventory.Entry) bool {
	got := expect(e)
	if got.ID != want.ID || got.URI != want.URI || got.Date != want.Date || got.Type != want.Type {
		return false
	}
	if want.Fingerprint != "" && e.Fingerprint != want.Fingerprint {
		return false
	}
	if want.Type == "revisit" {
		return e.Audit.Issue == "" && e.Issue == ""
	}
	return audit.ValidFull(e) && e.Audit.Header == want.Header && e.Audit.Payload["sha256"] == want.Payload
}

type repair struct {
	Offset, Extent        int64
	Source                recordSource
	Label, Action, Detail string
	Chain                 []recordSource
	Want                  expectation
}

type recordSource struct {
	Ref    string
	Extent int64
}

func recordLocation(e *inventory.Entry) recordSource {
	return recordSource{e.Capture.GetRef(), e.Capture.GetRle()}
}

func repairPrefix(file string) string { return "x/repair/" + inventory.HashString(file) + "/" }

func (p *planner) saveRepair(file string, e *inventory.Entry, edit repair) error {
	edit.Offset, edit.Extent = e.Capture.GetOffset(), e.Capture.GetRle()
	return p.run.Inventory.Put(repairPrefix(file)+fmt.Sprintf("%020d", edit.Offset), edit)
}

func entityLabel(donor *inventory.Entry) string {
	if audit.LegacyDonor(donor) {
		return "sha256:" + donor.Audit.Payload["sha256"]
	}
	return donor.Audit.Declared
}

func (p *planner) planLegacyLabel(ctx context.Context, e *inventory.Entry, file, label string) error {
	if e.Audit.Declared == label {
		return nil
	}
	key := repairPrefix(file) + fmt.Sprintf("%020d", e.Capture.GetOffset())
	var existing repair
	err := p.run.Inventory.Get(key, &existing)
	if err == nil && existing.Label == label && existing.Action == "corrected-legacy-chunked-digest" {
		return nil
	}
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	want, err := expectedRecord(ctx, e, label)
	if err != nil {
		return err
	}
	return p.saveRepair(file, e, repair{Source: recordLocation(e), Label: label,
		Action: "corrected-legacy-chunked-digest", Detail: e.Audit.Declared + " -> " + label, Want: want})
}

func (p *planner) planLegacyDonor(ctx context.Context, donor *inventory.Entry) error {
	file, err := p.run.LocalFile(donor)
	if err != nil {
		return err
	}
	key := repairPrefix(file) + fmt.Sprintf("%020d", donor.Capture.GetOffset())
	var planned repair
	err = p.run.Inventory.Get(key, &planned)
	if err == nil {
		return nil
	}
	if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	// Identical copies of a donor have to keep identical headers.
	label := entityLabel(donor)
	return p.run.VisitID(ctx, donor.Capture.GetRid(), func(copy *inventory.Entry) error {
		if err := p.run.Measure(ctx, copy); err != nil {
			return err
		}
		if copy.Fingerprint != donor.Fingerprint {
			return nil // Staged reference verification reports the conflict.
		}
		file, err := p.run.LocalFile(copy)
		if err != nil {
			return err
		}
		return p.planLegacyLabel(ctx, copy, file, label)
	})
}

func expectedRecord(ctx context.Context, e *inventory.Entry, label string) (want expectation, err error) {
	want = expect(e)
	want.Header, want.Payload, want.Fingerprint = e.Audit.Header, e.Audit.Payload["sha256"], e.Fingerprint
	if label == "" {
		return want, nil
	}
	record, err := (loader.FileStorageLoader{}).RecordAtExtent(ctx, e.Capture.GetRef(), e.Capture.GetRle())
	if err != nil {
		return want, err
	}
	record.WarcHeader().Set(gowarc.WarcPayloadDigest, label)
	want.Fingerprint, err = warcdigest.RecordFingerprint(record)
	return want, errors.Join(err, record.Close())
}

func (p *planner) planRecovery(ctx context.Context, e *inventory.Entry, f audit.Finding, original *inventory.Entry, backups *audit.Run) error {
	if f.Status == "legacy-chunked-digest" {
		donor := e
		if e.Capture.GetSrt() == "revisit" {
			var err error
			donor, _, err = p.run.Resolve(ctx, e, nil)
			if err != nil {
				return err
			}
			if err := p.run.Measure(ctx, donor); err != nil {
				return err
			}
		}
		if audit.LegacyDonor(donor) {
			if err := p.planLegacyDonor(ctx, donor); err != nil {
				return err
			}
		}
		if e.Capture.GetSrt() != "revisit" {
			return nil
		}
		if original == nil {
			return p.planLegacyLabel(ctx, e, f.File, entityLabel(donor))
		}
	}
	if f.Resolved() || e.Capture.GetSrt() != "revisit" || f.Status == "conflicting-id" {
		return nil
	}
	if audit.ValidFull(original) || audit.StaleOriginal(original) {
		label, action := "", "restored-original"
		if audit.StaleOriginal(original) {
			label, action = "sha256:"+original.Audit.Payload["sha256"], "restored-original-corrected-digest"
		}
		want, err := expectedRecord(ctx, original, label)
		if err != nil {
			return err
		}
		ref := original.Capture.GetRef()
		return p.saveRepair(f.File, e, repair{Source: recordLocation(original), Label: label, Action: action, Detail: ref, Want: want})
	}
	if backups != nil && (f.Status == "directly-dangling" || f.Status == "transitively-dangling") {
		repaired, err := p.planBackup(ctx, e, f, backups)
		if err != nil || repaired {
			return err
		}
	}
	if !p.verifyPayloads {
		return nil
	}
	alg, value, err := warcdigest.Parse(e.Audit.Declared)
	if err != nil {
		return nil
	}
	return p.run.Inventory.Put(fmt.Sprintf("x/wanted/%s:%x", alg, value), true)
}

func (p *planner) planBackup(ctx context.Context, e *inventory.Entry, f audit.Finding, backups *audit.Run) (bool, error) {
	_, _, err := p.run.Resolve(ctx, e, nil)
	var missing *inventory.MissingTarget
	if !errors.As(err, &missing) {
		return false, fmt.Errorf("reference changed during recovery planning: %w", err)
	}
	link := missing.Link.Capture
	donor, err := backups.LookupTarget(ctx, link)
	if diskspace.Exhausted(err) {
		return false, err
	}
	if err != nil {
		return false, p.run.AddFinding(audit.Finding{Status: "conflicting-backup", ID: f.ID, File: f.File, Offset: f.Offset, Detail: err.Error()})
	}
	if donor == nil || !inventory.TargetMatches(link, donor.Capture) {
		return false, nil
	}
	if err := backups.Measure(ctx, donor); err != nil {
		return false, err
	}
	if !audit.ValidFull(donor) && !audit.LegacyDonor(donor) {
		return false, nil
	}
	// A URI/date donor can still conflict with an ID already present.
	existing, err := p.run.ByID(ctx, donor.Capture.GetRid())
	if err != nil && !errors.Is(err, inventory.ErrConflictingID) {
		return false, err
	}
	if existing != nil || err != nil {
		return false, nil
	}
	_, chain, err := p.run.Resolve(ctx, e, donor)
	if err != nil {
		return false, err
	}
	if err := p.run.MeasureChain(ctx, e, chain); err != nil {
		return false, err
	}
	status, _ := audit.AssessChain(e, donor, chain)
	var label string
	switch status {
	case "legacy-chunked-digest":
		label = entityLabel(donor)
		if err := p.planLegacyLabel(ctx, e, f.File, label); err != nil {
			return false, err
		}
	case "output-consistent":
	default:
		return false, nil
	}
	donorLabel := label
	if donorLabel == donor.Audit.Declared {
		donorLabel = ""
	}
	restoreKey := "x/restore/" + inventory.HashString(donor.Capture.GetRid())
	var restore repair
	err = p.run.Inventory.Get(restoreKey, &restore)
	if errors.Is(err, badger.ErrKeyNotFound) {
		want, err := expectedRecord(ctx, donor, donorLabel)
		if err != nil {
			return false, err
		}
		restore = repair{Source: recordLocation(donor), Label: donorLabel, Want: want}
		if err := p.run.Inventory.Put(restoreKey, restore); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	} else if restore.Source != recordLocation(donor) || restore.Label != donorLabel {
		return false, fmt.Errorf("conflicting restore for donor %s", donor.Capture.GetRid())
	}
	if status == "legacy-chunked-digest" || e.Audit.Declared == donor.Audit.Declared {
		return true, nil
	}
	// Local-CDX pywb filters by the literal digest label. Materialize this
	// capture when its verified donor uses a different label for the same bytes.
	refs := []recordSource{recordLocation(e)}
	for _, link := range chain {
		refs = append(refs, recordLocation(link))
	}
	want := expect(e)
	want.Type, want.Header, want.Payload = donor.Capture.GetSrt(), e.Audit.Header, donor.Audit.Payload["sha256"]
	return true, p.saveRepair(f.File, e, repair{Chain: refs, Action: "restored-from-donor", Detail: donor.Capture.GetRef(), Want: want})
}
func (p *planner) listCandidates(ctx context.Context, source *audit.Run) error {
	// Each matching copy is reported once per digest even if a million
	// revisits reference the same missing donor.
	return source.Inventory.VisitEntries(func(e *inventory.Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !audit.ValidFull(e) {
			return nil
		}
		for alg, value := range e.Audit.Payload {
			label := alg + ":" + value
			var wanted bool
			err := p.run.Inventory.Get("x/wanted/"+label, &wanted)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			f := audit.Finding{Status: "digest-only-candidate", ID: e.Capture.GetRid(), Offset: e.Capture.GetOffset(), File: e.Capture.GetFilename(), Digest: label, Detail: e.Capture.GetRef()}
			p.run.Summary.Counts[f.Status]++
			if err := p.run.Inventory.Put("x/audit-finding/candidate/"+inventory.HashString(e.Capture.GetRef()+label), f); err != nil {
				return err
			}
		}
		return nil
	})
}

func writeRecoveryRecord(ctx context.Context, w *gowarc.Writer, source recordSource, label string) (err error) {
	r, err := (loader.FileStorageLoader{}).RecordAtExtent(ctx, source.Ref, source.Extent)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if label != "" {
		r.WarcHeader().Set(gowarc.WarcPayloadDigest, label)
	}
	_, err = w.Write(r)
	return err
}

func (p *planner) stageFile(ctx context.Context, path, rel, stage string) (err error) {
	dst := filepath.Join(stage, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if err := p.run.CheckFile(path, info); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Sync(), out.Close(), publication.SyncDir(filepath.Dir(dst))) }()

	locator, err := filewalker.MemberLocator(nil, dst)
	if err != nil {
		return err
	}
	compressed := strings.HasSuffix(strings.ToLower(rel), ".gz")
	var cursor int64
	err = p.run.Inventory.VisitPrefix(repairPrefix(rel), func(data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var edit repair
		if err := json.Unmarshal(data, &edit); err != nil {
			return err
		}
		if edit.Offset < cursor || edit.Extent <= 0 || edit.Offset > info.Size()-edit.Extent {
			return errors.New("invalid repair extent")
		}
		if _, err := io.CopyN(out, src, edit.Offset-cursor); err != nil {
			return err
		}
		offset, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if err := edit.write(ctx, out, offset, compressed); err != nil {
			return err
		}
		cursor = edit.Offset + edit.Extent
		if _, err := src.Seek(cursor, io.SeekStart); err != nil {
			return err
		}
		edit.Want.File = rel
		p.expected[location{locator, offset}] = edit.Want
		return p.run.AddFinding(audit.Finding{Status: edit.Action, File: rel, Offset: edit.Offset, NewOffset: &offset, ID: edit.Want.ID, Detail: edit.Detail})
	})
	if err != nil {
		return err
	}
	_, err = io.CopyN(out, src, info.Size()-cursor)
	return err
}

func (edit repair) write(ctx context.Context, out io.Writer, offset int64, compressed bool) (err error) {
	cfg := gowarc.WriterConfig{Offset: offset}
	if compressed {
		cfg.Compression = gowarc.Gzip
	}
	w, err := gowarc.NewWriter(out, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	if len(edit.Chain) == 0 {
		return writeRecoveryRecord(ctx, w, edit.Source, edit.Label)
	}
	load := loader.FileStorageLoader{}
	record, err := inventory.RebuildRecords(len(edit.Chain), func(i int) (gowarc.WarcRecord, error) {
		return load.RecordAtExtent(ctx, edit.Chain[i].Ref, edit.Chain[i].Extent)
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, record.Close()) }()
	_, err = w.Write(record)
	return err
}

func (p *planner) restoreDonors(ctx context.Context, stage string) (err error) {
	var out *os.File
	defer func() {
		if out != nil {
			err = errors.Join(err, out.Sync(), out.Close())
		}
	}()
	return p.run.Inventory.VisitPrefix("x/restore/", func(data []byte) error {
		if out == nil {
			var err error
			out, err = os.CreateTemp(stage, "recovered-donors-*.warc")
			if err != nil {
				return err
			}
		}
		var donor repair
		if err := json.Unmarshal(data, &donor); err != nil {
			return err
		}
		offset, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if err := donor.write(ctx, out, offset, false); err != nil {
			return err
		}
		locator, err := filewalker.MemberLocator(nil, out.Name())
		if err != nil {
			return err
		}
		donor.Want.File = filepath.Base(out.Name())
		p.expected[location{locator, offset}] = donor.Want
		return p.run.AddFinding(audit.Finding{Status: "restored-donor", File: filepath.Base(out.Name()), Offset: offset, ID: donor.Want.ID, Detail: donor.Source.Ref})
	})
}

func (p *planner) verify(ctx context.Context, stage string, verified, originals *audit.Run) error {
	if err := verified.Scan(ctx, stage); err != nil {
		return err
	}
	if !verified.Summary.Complete {
		return nil
	}
	affected := func(e *inventory.Entry, chain []*inventory.Entry) bool {
		if p.verifyPayloads || p.pending[e.Capture.GetRid()] {
			return true
		}
		for _, link := range append([]*inventory.Entry{e}, chain...) {
			if _, ok := p.expected[position(link)]; ok {
				return true
			}
		}
		return false
	}
	if err := verified.ExamineAffected(ctx, originals, affected, nil); err != nil {
		return err
	}
	for loc, want := range p.expected {
		status := "changed-record-missing"
		err := verified.VisitID(ctx, want.ID, func(e *inventory.Entry) error {
			if position(e) != loc {
				return nil
			}
			if err := verified.Measure(ctx, e); err != nil {
				return err
			}
			status = "changed-record-mismatch"
			if !want.matches(e) {
				return nil
			}
			if want.Type == "revisit" {
				donor, chain, err := verified.Resolve(ctx, e, nil)
				if err != nil {
					return nil
				}
				record, err := inventory.RebuildChain(ctx, e, donor, chain)
				if err != nil {
					return nil
				}
				if err := record.Close(); err != nil {
					return err
				}
			}
			status = ""
			return nil
		})
		if err != nil {
			return err
		}
		if status != "" {
			verified.Failed = true
			if err := verified.AddFinding(audit.Finding{Status: status, File: want.File, Offset: loc.offset, ID: want.ID}); err != nil {
				return err
			}
		}
	}
	return nil
}
