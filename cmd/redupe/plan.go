// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/version"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warcdigest"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warcwriterconfig"
)

const (
	actionRevisit = "revisit"
	actionFull    = "full"
)

type Finding struct {
	Source   string `json:"source"`
	Message  string `json:"message"`
	Blocking bool   `json:"blocking"`
}

type PeriodReport struct {
	Deferred    int64     `json:"deferredRevisits,omitzero"`
	Selected    int64     `json:"selectedRecords"`
	Aliases     int64     `json:"aliases"`
	Referenced  int64     `json:"referenceLinks"`
	CrossPeriod int64     `json:"crossPeriodPayloadDependencies"`
	Full        int64     `json:"plannedFullRecords,omitzero"`
	Revisits    int64     `json:"plannedRevisits,omitzero"`
	Expansion   int64     `json:"estimatedUncompressedPayloadExpansionBytes,omitzero"`
	Verified    int64     `json:"verified"`
	Unchecked   int64     `json:"unchecked"`
	Failed      int64     `json:"failed"`
	Findings    []Finding `json:"findings,omitempty"`
	Completed   bool      `json:"completed"`
}

type Report struct {
	FindingsArtifact string                   `json:"findingsArtifact,omitempty"`
	FindingCount     int64                    `json:"findingCount"`
	Version          string                   `json:"toolVersion"`
	Configuration    RedupeConfiguration      `json:"configuration"`
	Fingerprint      string                   `json:"inventoryConfigurationSha256"`
	Audit            bool                     `json:"audit"`
	Planning         string                   `json:"planning"`
	Periods          map[string]*PeriodReport `json:"periods"`
	Findings         []Finding                `json:"findings,omitempty"`
}

type planned struct {
	Ref           string             `json:"sourceRef"`
	ID            string             `json:"recordId"`
	Period        string             `json:"period"`
	Action        string             `json:"action"`
	Donor         string             `json:"payloadDonor,omitempty"`
	Target        *gowarc.RevisitRef `json:"target,omitempty"`
	PayloadSHA256 string             `json:"payloadSha256,omitempty"`
}

func (o *RedupeOptions) addFinding(y string, f Finding) error {
	o.report.FindingCount++
	if o.findings != nil {
		if err := json.MarshalEncode(jsontext.NewEncoder(o.findings), struct {
			Finding

			Period string `json:"period,omitempty"`
		}{f, y}); err != nil {
			return err
		}
	}
	if y == "" {
		if len(o.report.Findings) < 100 {
			o.report.Findings = append(o.report.Findings, f)
		}
	} else {
		r := o.periodReport(y)
		if len(r.Findings) < 100 {
			r.Findings = append(r.Findings, f)
		}
	}
	return nil
}

func (o *RedupeOptions) period(date time.Time) string {
	layout := "2006"
	switch o.Interval {
	case "month":
		layout = "2006-01"
	case "day":
		layout = "2006-01-02"
	}
	return date.UTC().Format(layout)
}

func (o *RedupeOptions) periodReport(period string) *PeriodReport {
	if o.report.Periods[period] == nil {
		o.report.Periods[period] = &PeriodReport{}
	}
	return o.report.Periods[period]
}

func (o *RedupeOptions) Run(ctx context.Context) (err error) {
	if err := o.Validate(); err != nil {
		return err
	}
	if err := o.checkReportPaths(ctx); err != nil {
		return err
	}
	planning := "payloads verified while writing"
	if o.Audit {
		planning = "reference and dependency counts from WARC headers"
		if o.VerifyPayloads {
			planning = "verified rewrite counts"
		}
	} else if o.VerifyPayloads {
		planning = "payloads verified while writing and on staged output"
	}
	o.report = Report{Version: version.SoftwareVersion(), Configuration: o.configuration(), Audit: o.Audit,
		Planning: planning, Periods: map[string]*PeriodReport{}}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.addFinding("", Finding{Message: err.Error(), Blocking: true}))
		}
		if o.ReportPath != "" {
			err = errors.Join(err, writeJSON(o.ReportPath, o.report))
		} else if o.reportWriter != nil {
			err = errors.Join(err, json.MarshalEncode(jsontext.NewEncoder(o.reportWriter), o.report))
		}
	}()
	if err = o.open(ctx); err != nil {
		return err
	}
	run := &stream{RedupeOptions: o, stages: make(map[string]*periodOutput), previewSources: make(map[uint64]bool)}
	if o.report.Configuration.OneToOne {
		run.identityOwners = make(map[string]uint64)
	}
	defer func() { err = errors.Join(err, run.cleanup()) }()
	slog.Info("Redupe scanning source WARCs", "workers", o.Concurrency)
	if err = run.scanInputs(ctx); err != nil {
		return err
	}
	if o.report.Fingerprint, err = o.fingerprint(); err != nil {
		return err
	}
	if o.Audit {
		if err = o.checkSources(ctx, run.previewSources); err != nil {
			return err
		}
	} else if err = run.publish(ctx); err != nil {
		return err
	}
	for _, period := range o.report.Periods {
		if period.Failed > 0 {
			return errors.New("blocking findings prevent complete reconstruction; see report")
		}
	}
	return nil
}

func (o *RedupeOptions) periods() []string {
	periods := make([]string, 0, len(o.report.Periods))
	for period := range o.report.Periods {
		periods = append(periods, period)
	}
	slices.Sort(periods)
	return periods
}

type outputRecord struct {
	Period     string            `json:"period"`
	Location   location          `json:"l"`
	Type       gowarc.RecordType `json:"t"`
	TargetID   string            `json:"ri,omitempty"`
	Profile    string            `json:"p,omitempty"`
	TargetURI  string            `json:"ru,omitempty"`
	TargetDate string            `json:"rd,omitempty"`
	Digest     string            `json:"dig,omitempty"`
	Payload    string            `json:"sha,omitempty"`
	URI        string            `json:"u,omitempty"`
	Date       string            `json:"d,omitempty"`
}

const outputPrefix = "out/"
const donorPrefix = "donor/"

func outputKey(id string) string { return outputPrefix + inventory.HashString(id) }

func (o *stream) fail(period string, row inventory.ReferenceOccurrence, err error) error {
	if diskspace.Exhausted(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, warcdigest.ErrRead) {
		return err
	}
	target := row.TargetID
	if target == "" && row.TargetURI != "" {
		target = row.TargetURI + " " + row.TargetDate
	}
	if missing, ok := errors.AsType[*inventory.MissingReference](err); ok {
		target = missing.Identity
	}
	ref := o.storageRef(row)
	slog.Warn("Cannot reconstruct capture", "source", ref, "period", period, "id", row.ID, "target", target, "error", err)
	o.periodReport(period).Failed++
	return o.addFinding(period, Finding{ref, fmt.Sprintf("record %s target %q: %v", row.ID, target, err), true})
}

// Check names during preview too, before opening any output for this source.
func (o *stream) claimIdentity(period string, file uint64) error {
	path := o.sources[file].Path
	key := period + "/" + warcwriterconfig.IdentityBase(path)
	if owner, claimed := o.identityOwners[key]; claimed {
		if owner != file {
			return fmt.Errorf("one-to-one filename collision in %s between %q and %q", period, o.sources[owner].Path, path)
		}
		return nil
	}
	o.identityOwners[key] = file
	stage := o.stages[period]
	if stage == nil {
		return nil
	}
	if err := o.activate(stage); err != nil {
		return err
	}
	return stage.identities.Start(o.writerCtx, file, path)
}

// accept runs once per source occurrence. Retain only locations for deferred
// records. Even a pending revisit can already be a link in another chain.
func (o *stream) accept(ctx context.Context, period string, row inventory.ReferenceOccurrence, rec *gowarc.Record) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	yr := o.periodReport(period)
	if yr.Selected == 0 && !o.Audit {
		if err := o.startPeriod(period); err != nil {
			return false, err
		}
	}
	yr.Selected++
	stage := o.stages[period]
	if o.identityOwners != nil {
		if err := o.claimIdentity(period, row.File); err != nil {
			return false, err
		}
	}
	if stage != nil {
		stage.used[row.File] = true
	}
	if row.ID == "" {
		return false, o.fail(period, row, errors.New(row.Issue))
	}
	first, found, _, err := o.inventory.ByID(ctx, row.ID)
	if err != nil {
		return false, err
	}
	if found {
		same := first.ReferenceRecord == row.ReferenceRecord
		if same && (!o.Audit || o.VerifyPayloads) {
			o.used(period)[first.File] = true
			original, err := o.sources[first.File].load(ctx, first)
			if err != nil {
				return false, err
			}
			expected, err := warcdigest.RecordFingerprint(original)
			if err = errors.Join(err, original.Close()); err != nil {
				return false, err
			}
			actual, err := warcdigest.RecordFingerprint(rec.WarcRecord)
			if err != nil {
				return false, err
			}
			same = expected == actual
		}
		if !same {
			o.hasConflict = true
			first.Issue = "conflicting record ID " + row.ID
			if err := o.inventory.Register(first); err != nil {
				return false, err
			}
			return false, o.fail(period, row, errors.New(first.Issue))
		}
		yr.Aliases++
		if o.Manifest && stage != nil {
			return false, o.queue("alias", row)
		}
		return false, nil
	}
	if err := o.inventory.Register(row); err != nil {
		return false, err
	}
	o.hasContext = o.hasContext || row.Context != ""
	o.needsURI = o.needsURI || row.NeedsURI()
	if stage == nil && !o.Audit {
		return false, nil
	}
	return true, nil
}

func (o *stream) used(period string) map[uint64]bool {
	if stage := o.stages[period]; stage != nil {
		return stage.used
	}
	return o.previewSources
}

type deferredRecord struct {
	ID string
	inventory.ReferenceLocation
}

func (o *stream) queue(kind string, row inventory.ReferenceOccurrence) error {
	return o.inventory.Put(fmt.Sprintf("%s/%020d/%020d", kind, row.File, row.Offset), deferredRecord{row.ID, row.ReferenceLocation})
}

func (o *stream) finishPending(ctx context.Context) error {
	for _, kind := range []string{"pending", "alias"} {
		err := o.inventory.VisitPrefix(kind+"/", func(data []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var pending deferredRecord
			if err := json.Unmarshal(data, &pending); err != nil {
				return err
			}
			row, found, _, err := o.inventory.ByID(ctx, pending.ID)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("missing deferred record %s in source index", pending.ID)
			}
			date, _ := time.Parse(time.RFC3339Nano, row.Date)
			period := o.period(date)
			if kind == "pending" {
				return o.process(ctx, period, row, nil)
			}
			if o.periodReport(period).Failed > 0 {
				return nil
			}
			canonical := o.storageRef(row)
			row.ReferenceLocation = pending.ReferenceLocation
			var output outputRecord
			if err := o.inventory.Get(outputKey(row.ID), &output); err != nil {
				return err
			}
			stage := o.stages[period]
			if err := o.activate(stage); err != nil {
				return err
			}
			p := planned{Ref: o.storageRef(row), ID: row.ID, Period: period, Action: "alias", Donor: canonical}
			return json.MarshalEncode(stage.manifest, manifestEntry{p, output.Location})
		})
		if err != nil {
			return err
		}
	}
	if !o.hasConflict && !o.hasContext {
		return nil
	}
	// A late conflicting copy invalidates every period that already used it,
	// including through a chain. Only conflicts require this extra resolution.
	return o.inventory.Visit(ctx, func(row inventory.ReferenceOccurrence) error {
		date, _ := time.Parse(time.RFC3339Nano, row.Date)
		period := o.period(date)
		if o.hasConflict && o.periodReport(period).Failed == 0 {
			if _, err := o.resolve(ctx, period, row); err != nil {
				if _, problem := errors.AsType[inventory.ReferenceError](err); !problem {
					return err
				}
				return o.fail(period, row, err)
			}
		}
		if row.Context != "" {
			return o.reportContext(ctx, row, period)
		}
		return nil
	})
}

func (o *stream) process(ctx context.Context, period string, row inventory.ReferenceOccurrence, rec *gowarc.Record) (resultErr error) {
	work, err := o.prepare(ctx, period, row, rec)
	if err != nil || work == nil {
		return err
	}
	wr, err := work.rebuild(ctx, rec)
	if err != nil {
		if work.loadErr != nil {
			return err
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.fail(period, row, err)
	}
	defer func() { resultErr = errors.Join(resultErr, wr.Close()) }()
	p := work.plan
	p.PayloadSHA256, err = inventory.PayloadHash(wr)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	yr := o.periodReport(period)
	yr.Verified++
	if err := o.selectAction(wr, row, &p); err != nil {
		return err
	}
	if !o.Audit {
		if yr.Failed > 0 {
			return nil
		}
		stage := o.stages[period]
		if err := o.activate(stage); err != nil {
			return err
		}
		output, err := o.writeRecord(o.writerCtx, stage, row.File, wr, p)
		if err != nil {
			return err
		}
		if err := o.inventory.Put(outputKey(row.ID), output); err != nil {
			return err
		}
		if stage.manifest != nil {
			if err := json.MarshalEncode(stage.manifest, manifestEntry{p, output.Location}); err != nil {
				return err
			}
		}
	}
	if p.Action == actionFull && !row.Truncated {
		return o.registerDonor(wr, p)
	}
	return nil
}

type captureWork struct {
	plan    planned
	chain   []inventory.ReferenceOccurrence
	sources []sourceSnapshot
	loadErr error
}

func (o *stream) resolve(ctx context.Context, period string, row inventory.ReferenceOccurrence) ([]inventory.ReferenceOccurrence, error) {
	if o.Audit && !o.VerifyPayloads {
		return o.inventory.Resolve(ctx, row)
	}
	// URI lookups run after the scan, when every candidate is registered.
	return o.inventory.ResolveWithEvidence(ctx, row, func(candidate inventory.ReferenceOccurrence) (gowarc.WarcRecord, error) {
		o.used(period)[candidate.File] = true
		return o.sources[candidate.File].load(ctx, candidate)
	})
}

func (o *stream) prepare(ctx context.Context, period string, row inventory.ReferenceOccurrence, rec *gowarc.Record) (*captureWork, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec != nil {
		accepted, err := o.accept(ctx, period, row, rec)
		if err != nil || !accepted {
			return nil, err
		}
	}
	yr := o.periodReport(period)
	chain, err := o.resolve(ctx, period, row)
	if err != nil {
		_, missing := errors.AsType[*inventory.MissingReference](err)
		if missing && rec != nil {
			yr.Deferred++
			return nil, o.queue("pending", row)
		}
		if _, problem := errors.AsType[inventory.ReferenceError](err); !missing && !problem {
			return nil, err
		}
		return nil, o.fail(period, row, err)
	}
	p := planned{Ref: o.storageRef(row), ID: row.ID, Period: period, Action: "copy"}
	for _, link := range chain[1:] {
		yr.Referenced++
		date, _ := time.Parse(time.RFC3339Nano, link.Date)
		if o.period(date) != period {
			yr.CrossPeriod++
		}
	}
	if row.Type == gowarc.Revisit {
		p.Donor = o.storageRef(chain[len(chain)-1])
	}
	if o.Audit && !o.VerifyPayloads {
		yr.Unchecked++
		return nil, nil
	}

	// Snapshot only the links needed by this worker before releasing the lock.
	// A subsequent conflicting ID is caught by finishPending before publication.
	var sources []sourceSnapshot
	if rec == nil || len(chain) > 1 {
		sources = make([]sourceSnapshot, len(chain))
		for i, link := range chain {
			sources[i] = o.sources[link.File]
			o.used(period)[link.File] = true
		}
	}
	return &captureWork{plan: p, chain: chain, sources: sources}, nil
}

func (work *captureWork) rebuild(ctx context.Context, rec *gowarc.Record) (gowarc.WarcRecord, error) {
	// RebuildRecords owns each record returned by the callback.
	return inventory.RebuildRecords(len(work.chain), func(i int) (gowarc.WarcRecord, error) {
		if i == 0 && rec != nil {
			current := rec.WarcRecord
			rec.WarcRecord = nil
			return current, nil
		}
		var loaded gowarc.WarcRecord
		loaded, work.loadErr = work.sources[i].load(ctx, work.chain[i])
		return loaded, work.loadErr
	})
}

func (o *RedupeOptions) selectAction(record gowarc.WarcRecord, row inventory.ReferenceOccurrence, p *planned) error {
	yr := o.periodReport(p.Period)
	if record.Type() != gowarc.Response && record.Type() != gowarc.Resource {
		yr.Full++
		return nil
	}
	p.Action = actionFull
	var target gowarc.RevisitRef
	if !row.Truncated {
		err := o.inventory.Get(donorKey(p.Period, record.Type(), p.PayloadSHA256), &target)
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		block, _ := record.Block().(gowarc.HttpBlock)
		if err == nil && (block == nil || !block.HasTrailers()) &&
			referenceSize(&target) < warc.StoredBodyLength(record)-int64(o.MinimumSizeGain) {
			p.Action, p.Target = actionRevisit, &target
			yr.Revisits++
			return nil
		}
	}
	yr.Full++
	if row.Type == gowarc.Revisit {
		if block, ok := record.Block().(gowarc.HttpBlock); ok {
			yr.Expansion += block.PayloadLength()
		} else {
			yr.Expansion += record.Block().Size()
		}
	}
	return nil
}

func donorKey(period string, kind gowarc.RecordType, digest string) string {
	return donorPrefix + period + "/" + kind.String() + "/" + digest
}

func (o *RedupeOptions) registerDonor(wr gowarc.WarcRecord, p planned) error {
	key := donorKey(p.Period, wr.Type(), p.PayloadSHA256)
	target, err := wr.CreateRevisitRef(gowarc.ProfileIdenticalPayloadDigestV1_1)
	if err != nil {
		return err
	}
	return o.inventory.PutIfAbsent(key, target)
}

func (o *RedupeOptions) reportContext(ctx context.Context, row inventory.ReferenceOccurrence, period string) error {
	for id := range strings.SplitSeq(row.Context, "\x00") {
		if id == "" {
			continue
		}
		samePeriod := false
		err := o.inventory.VisitID(ctx, id, func(other inventory.ReferenceOccurrence) error {
			date, _ := time.Parse(time.RFC3339Nano, other.Date)
			samePeriod = samePeriod || o.period(date) == period
			return nil
		})
		if err != nil {
			return err
		}
		if !samePeriod {
			if err := o.addFinding(period, Finding{o.storageRef(row), "contextual reference outside this period: " + id, false}); err != nil {
				return err
			}
		}
	}
	return nil
}

func referenceSize(r *gowarc.RevisitRef) int64 {
	return int64(len(gowarc.WarcRefersTo) + len(r.TargetRecordId) + len(gowarc.WarcProfile) + len(r.Profile) + len(gowarc.WarcRefersToTargetURI) + len(r.TargetUri) + len(gowarc.WarcRefersToDate) + len(r.TargetDate))
}
