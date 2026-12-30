// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/publication"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/version"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
)

type location struct {
	File   string `json:"file"`
	Offset int64  `json:"offset"`
}

type manifestEntry struct {
	planned

	Output location `json:"output"`
}

type completion struct {
	Report    Report            `json:"report"`
	Period    string            `json:"period"`
	Checksums map[string]string `json:"sha256"`
}

func writeJSON(path string, value any) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".redupe-json-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	encoder := jsontext.NewEncoder(f, jsontext.WithIndent("  "))
	err = json.MarshalEncode(encoder, value)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = publication.Rename(f.Name(), path, true); err != nil {
		return err
	}
	return publication.SyncDir(filepath.Dir(path))
}

func directoryChecksums(dir string) (map[string]string, error) {
	sums := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected non-regular output")
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "completion.json" {
			return nil
		}
		sum, err := fileChecksum(path)
		if err != nil {
			return err
		}
		sums[filepath.ToSlash(rel)] = sum
		return nil
	})
	return sums, err
}

func fileChecksum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), errors.Join(err, f.Close())
}

var errCompletionFingerprint = errors.New("completed period's inventory/configuration differs")

func readCompletion(dir, fingerprint string) (completed completion, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "completion.json"))
	if err != nil {
		return completed, fmt.Errorf("existing period has no completion report: %w", err)
	}
	if err = json.Unmarshal(data, &completed); err != nil {
		return completed, err
	}
	if completed.Period != filepath.Base(dir) {
		return completed, errors.New("completion report period differs from destination")
	}
	if completed.Report.Fingerprint != fingerprint {
		return completed, errCompletionFingerprint
	}
	sums, err := directoryChecksums(dir)
	if err != nil {
		return completed, err
	}
	if len(sums) != len(completed.Checksums) {
		return completed, errors.New("completed period's files changed")
	}
	for path, sum := range sums {
		if completed.Checksums[path] != sum {
			return completed, fmt.Errorf("completed output checksum mismatch: %s", path)
		}
	}
	return completed, nil
}

func syncOutputFiles(dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("unexpected non-regular output")
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
}

func (o *stream) publish(ctx context.Context) error {
	output, err := filepath.Abs(o.OutputDir)
	if err != nil {
		return err
	}
	identity := o.report.Fingerprint + ":" + output
	var previous string
	if err := o.getState("!run", &previous); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	if previous != "" && previous != identity {
		return errors.New("source inventory or effective configuration changed; use a new index and output directory")
	}
	// Validate existing periods up front, including ones outside the current selection.
	entries, err := os.ReadDir(output)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		period := entry.Name()
		if !managedPeriod(period) || strings.HasPrefix(period, ".redupe-") {
			continue
		}
		dir := filepath.Join(output, period)
		_, selected := o.report.Periods[period]
		if !selected {
			if !entry.IsDir() {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, "completion.json")); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
		}
		if !entry.IsDir() {
			return fmt.Errorf("period destination is not a directory: %s", dir)
		}
		completed, err := readCompletion(dir, o.report.Fingerprint)
		if err != nil {
			return err
		}
		if selected {
			if report := completed.Report.Periods[period]; report != nil {
				o.report.Periods[period] = report
			}
			o.report.Periods[period].Completed = true
		}
	}
	if err := o.putState("!run", identity); err != nil {
		return err
	}
	for _, period := range o.periods() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !o.report.Periods[period].Completed {
			if err := o.publishPeriod(ctx, output, period); err != nil {
				return err
			}
		}
	}
	return nil
}

type periodOutput struct {
	dir        string
	identities *warcwriterconfig.IdentitySet
	config     *warcwriterconfig.WarcWriterConfig
	manifest   *jsontext.Encoder
	file       *os.File
	used       map[uint64]bool
}

func (s *periodOutput) close() error {
	var err error
	if s.file != nil {
		err = errors.Join(s.file.Sync(), s.file.Close())
		s.file, s.manifest = nil, nil
	}
	if s.identities != nil {
		err = errors.Join(err, s.identities.Release())
	}
	if s.config != nil {
		err = errors.Join(err, s.config.Close())
	}
	return err
}

func (o *stream) cleanup() error {
	var err error
	for _, stage := range o.stages {
		if stage != nil {
			err = errors.Join(err, stage.close(), os.RemoveAll(stage.dir))
		}
	}
	return err
}

// A nil stage denotes an existing destination. Its completion and checksums
// must still match the final source fingerprint before anything is published.
func (o *stream) startPeriod(period string) error {
	output, err := filepath.Abs(o.OutputDir)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(filepath.Join(output, period)); err == nil {
		o.stages[period] = nil
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	key := "!stage/" + period
	var stale string
	if err := o.getState(key, &stale); err == nil {
		if filepath.Dir(stale) != output || !strings.HasPrefix(filepath.Base(stale), ".redupe-"+period+"-") {
			return errors.New("invalid saved staging path")
		}
		if err := os.RemoveAll(stale); err != nil {
			return err
		}
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	dir, err := os.MkdirTemp(output, ".redupe-"+period+"-")
	if err != nil {
		return err
	}
	stage := &periodOutput{dir: dir, used: make(map[uint64]bool)}
	o.stages[period] = stage
	if err := o.putState(key, dir); err != nil {
		return err
	}
	config := o.WriterConfig.ForDirectory(dir)
	info := func(b gowarc.WarcRecordBuilder) error {
		_, err := b.WriteString("software: " + version.SoftwareVersion() + "\r\ndescription: redupe self-contained UTC period " + period + "\r\n")
		return err
	}
	if config.OneToOneWriter {
		stage.identities = config.NewIdentitySet(info)
	} else {
		config.FileWriterOptions = append(config.FileWriterOptions, gowarc.WithWarcInfoFunc(info))
	}
	stage.config = config
	return nil
}

// Bound open writers even when captures alternate between many days.
// A closed writer scope can create new WARCs using the shared serial.
func (o *stream) activate(stage *periodOutput) error {
	const maxActive = 4
	if slices.Contains(o.active, stage) {
		return nil
	}
	if len(o.active) == maxActive {
		if err := o.active[0].close(); err != nil {
			return err
		}
		o.active = o.active[1:]
	}
	if o.Manifest {
		f, err := os.OpenFile(filepath.Join(stage.dir, "manifest.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		stage.file = f
		stage.manifest = jsontext.NewEncoder(f)
	}
	o.active = append(o.active, stage)
	return nil
}

func (o *stream) publishPeriod(ctx context.Context, output, period string) error {
	stage := o.stages[period]
	if stage == nil {
		return fmt.Errorf("missing or incomplete destination for %s", period)
	}
	dir := stage.dir
	key := "!stage/" + period
	if err := stage.close(); err != nil {
		return err
	}
	yr := o.periodReport(period)
	if yr.Failed > 0 {
		return nil
	}
	if stage.identities != nil {
		if err := stage.identities.Finish(ctx); err != nil {
			return err
		}
	}
	slog.Info("Redupe verifying staged period", "period", period, "verifyPayloads", o.VerifyPayloads)
	checksums, err := o.verifyPeriod(ctx, dir, yr.Selected-yr.Aliases)
	if err != nil {
		return err
	}
	if err := o.checkSources(ctx, stage.used); err != nil {
		return err
	}
	if err := syncOutputFiles(dir); err != nil {
		return err
	}
	report := o.report
	completed := *yr
	completed.Completed = true
	report.Periods = map[string]*PeriodReport{period: &completed}
	if err := writeJSON(filepath.Join(dir, "completion.json"), completion{report, period, checksums}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publication.SyncDir(dir); err != nil {
		return err
	}
	if err := publication.Rename(dir, filepath.Join(output, period), false); err != nil {
		return err
	}
	yr.Completed = true
	delete(o.stages, period)
	if err := publication.SyncDir(output); err != nil {
		return err
	}
	return o.state.Update(func(tx *badger.Txn) error { return tx.Delete([]byte(key)) })
}

func (o *RedupeOptions) writeRecord(ctx context.Context, stage *periodOutput, source uint64, wr gowarc.WarcRecord, p planned) (_ outputRecord, resultErr error) {
	if p.Action == actionFull || p.Action == actionRevisit {
		wr.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+p.PayloadSHA256)
	}
	if p.Action == actionRevisit {
		revisit, err := wr.ToRevisitRecord(p.Target)
		if err != nil {
			return outputRecord{}, err
		}
		defer func() { resultErr = errors.Join(resultErr, revisit.Close()) }()
		wr = revisit
	}
	loc, err := stage.write(ctx, source, wr)
	if err != nil {
		return outputRecord{}, err
	}
	headers := inventory.ReferenceHeaders(wr)
	output := outputRecord{
		Period: p.Period, Location: loc,
		Type: wr.Type(), URI: headers.URI, Date: headers.Date, TargetID: headers.TargetID,
		TargetURI: headers.TargetURI, TargetDate: headers.TargetDate, Profile: headers.Profile,
		Digest: wr.WarcHeader().Get(gowarc.WarcPayloadDigest),
	}
	if o.VerifyPayloads {
		output.Payload = p.PayloadSHA256
	}
	return output, nil
}

func (stage *periodOutput) write(ctx context.Context, source uint64, wr gowarc.WarcRecord) (location, error) {
	if stage.identities != nil {
		name, offset, err := stage.identities.Write(source, wr)
		return location{name, offset}, err
	}
	date, err := wr.Date()
	if err != nil {
		return location{}, err
	}
	writer, err := stage.config.GetWarcWriterContext(ctx, "", date)
	if err != nil {
		return location{}, err
	}
	result, err := writer.Write(wr)
	if err != nil {
		return location{}, err
	}
	offset, size, ok := result.Position.PhysicalRange()
	if !ok || offset < 0 || size <= 0 || result.FileName == "" {
		return location{}, errors.New("missing physical output location")
	}
	name := result.FileName
	if !filepath.IsAbs(name) {
		name = filepath.Join(stage.dir, name)
	}
	name, err = filepath.Rel(stage.dir, name)
	if err != nil {
		return location{}, err
	}
	return location{filepath.ToSlash(name), offset}, nil
}

func (o *RedupeOptions) verifyPeriod(ctx context.Context, dir string, expected int64) (map[string]string, error) {
	var count int64
	sums := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected non-regular output")
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "manifest.jsonl" && o.Manifest {
			sums[rel], err = fileChecksum(path)
			return err
		}
		if !strings.HasSuffix(rel, ".warc") && !strings.HasSuffix(rel, ".warc.gz") {
			return fmt.Errorf("unexpected output file: %s", rel)
		}
		records, sum, err := o.verifyFile(ctx, dir, path, rel)
		count += records
		sums[rel] = sum
		return err
	})
	if err != nil {
		return nil, err
	}
	if count != expected {
		return nil, fmt.Errorf("output record count %d does not match inventory %d", count, expected)
	}
	return sums, nil
}

func (o *RedupeOptions) verifyFile(ctx context.Context, dir, path, rel string) (count int64, sum string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	hash := sha256.New()
	var options []gowarc.WarcRecordOption
	if !o.VerifyPayloads {
		options = append(options, gowarc.WithHeaderOnly())
	}
	reader, err := gowarc.NewReader(io.TeeReader(file, hash), gowarc.ReaderConfig{}, options...)
	if err != nil {
		return 0, "", err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	first := true
	for rec, readErr := range reader.Records() {
		if readErr == nil {
			readErr = ctx.Err()
		}
		if readErr == nil {
			readErr = inventory.ReferenceFramingError(rec)
		}
		if readErr == nil {
			if first {
				if rec.WarcRecord.Type() != gowarc.Warcinfo {
					readErr = errors.New("missing output warcinfo")
				} else if o.VerifyPayloads {
					readErr = inventory.VerifyRecord(rec.WarcRecord)
				}
			} else {
				count++
				readErr = o.verifyOutputRecord(ctx, dir, rec.WarcRecord, location{rel, rec.Offset})
			}
		}
		if err := errors.Join(readErr, rec.Close()); err != nil {
			return count, "", fmt.Errorf("%s at %d: %w", rel, rec.Offset, err)
		}
		first = false
	}
	if first {
		return count, "", errors.New("output file has no warcinfo")
	}
	if _, err := io.Copy(hash, file); err != nil {
		return count, "", err
	}
	return count, hex.EncodeToString(hash.Sum(nil)), nil
}

func (o *RedupeOptions) verifyOutputRecord(ctx context.Context, dir string, wr gowarc.WarcRecord, loc location) (err error) {
	var expected outputRecord
	if err := o.inventory.Get(outputKey(wr.RecordId()), &expected); err != nil {
		return err
	}
	headers := inventory.ReferenceHeaders(wr)
	if expected.Location != loc || expected.Type != wr.Type() || expected.URI != headers.URI || expected.Date != headers.Date ||
		expected.TargetID != headers.TargetID || expected.TargetURI != headers.TargetURI || expected.TargetDate != headers.TargetDate || expected.Profile != headers.Profile ||
		expected.Digest != wr.WarcHeader().Get(gowarc.WarcPayloadDigest) {
		return errors.New("output record differs from the written record")
	}
	var donor outputRecord
	if wr.Type() == gowarc.Revisit {
		if headers.Issue != "" || headers.TargetID == "" {
			return errors.New("invalid output revisit target")
		}
		if err := o.inventory.Get(outputKey(headers.TargetID), &donor); err != nil {
			return fmt.Errorf("output revisit target is outside period: %w", err)
		}
		if donor.Period != expected.Period || (donor.Type != gowarc.Response && donor.Type != gowarc.Resource) ||
			donor.URI != headers.TargetURI || donor.Date != headers.TargetDate || donor.Digest != expected.Digest {
			return errors.New("output revisit does not match a full donor in its period")
		}
	}
	if !o.VerifyPayloads {
		return nil
	}
	if wr.Type() == gowarc.Revisit {
		if err := inventory.VerifyBlock(wr); err != nil {
			return err
		}
		ref := fmt.Sprintf("warcfile:%s#%d", filepath.Join(dir, filepath.FromSlash(donor.Location.File)), donor.Location.Offset)
		full, err := (loader.FileStorageLoader{}).RecordByStorageRef(ctx, ref)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, full.Close()) }()
		reconstructed, err := loader.ReconstructIdentical(wr, full)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, reconstructed.Close()) }()
		wr = reconstructed
	}
	if err := inventory.VerifyRecord(wr); err != nil {
		return err
	}
	actual, err := inventory.PayloadHash(wr)
	if err != nil {
		return err
	}
	if actual != expected.Payload {
		return errors.New("output payload differs from source")
	}
	return nil
}
