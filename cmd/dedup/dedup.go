// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package dedup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcdigest"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/workerpool"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const badgerRecommendedMaxFileDescr = 65535

const (
	BufferMaxMem     = "max-buffer-mem"
	BufferMaxMemHelp = "the maximum bytes of memory allowed for each buffer before overflowing to disk"

	DedupSizeGain     = "min-size-gain"
	DedupSizeGainHelp = `minimum bytes one must earn to perform a deduplication`

	MinIndexDiskFree     = "min-index-disk-free"
	MinIndexDiskFreeHelp = `minimum free space on disk to allow index writing`

	RecordTypes     = "record-types"
	RecordTypesHelp = `comma separated list of record types to deduplicate. Other record types are written as is.`

	Deterministic     = "deterministic"
	DeterministicHelp = `force deterministic execution order (single worker and sorted input paths)`
)

type DedupOptions struct {
	runStarted, runSucceeded bool
	addMissingDigests        bool
	policy                   warc.Policy
	readProfile              string
	Force                    bool
	Paths                    []string
	Concurrency              int
	DigestIndex              *index.DigestIndex
	FileIndex                *index.FileIndex
	WarcWriterConfig         *warcwriterconfig.WarcWriterConfig
	MinimumSizeGain          bytesize.Size
	MinWARCDiskFree          bytesize.Size
	MinIndexDiskFree         bytesize.Size
	ContinueOnError          bool
	RecordTypes              []gowarc.RecordType
	FileWalker               *filewalker.FileWalker
	WarcRecordOptions        []gowarc.WarcRecordOption
	Deterministic            bool
	OpenInputFileHook        hooks.OpenInputFileHook
	CloseInputFileHook       hooks.CloseInputFileHook
	OpenOutputFileHook       hooks.OpenOutputFileHook
	CloseOutputFileHook      hooks.CloseOutputFileHook
}

// Close releases the resources owned by the options. Call it after Run returns.
// Repeated calls are safe; Close must not run concurrently with Run or itself.
func (o *DedupOptions) Close() error {
	var err error
	if o.WarcWriterConfig != nil {
		err = errors.Join(err, o.WarcWriterConfig.Close())
		o.WarcWriterConfig = nil
	}
	if o.FileIndex != nil {
		err = errors.Join(err, o.FileIndex.Close())
		o.FileIndex = nil
	}
	if o.FileWalker != nil {
		err = errors.Join(err, o.FileWalker.Close())
		o.FileWalker = nil
	}
	if o.DigestIndex != nil {
		if o.runStarted && o.runSucceeded && err == nil {
			err = errors.Join(err, o.DigestIndex.CommitOutputRun())
		}
		err = errors.Join(err, o.DigestIndex.Close())
		o.DigestIndex = nil
	}
	return err
}

type DedupFlags struct {
	WarcFileFlags         flag.WarcIteratorFlags
	InputHookFlags        *flag.InputHookFlags
	OutputHookFlags       *flag.OutputHookFlags
	FileWalkerFlags       flag.FileWalkerFlags
	WarcWriterConfigFlags *flag.WarcWriterConfigFlags
	UtilFlags             flag.UtilFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	IndexFlags            flag.IndexFlags
	ConcurrencyFlags      flag.ConcurrencyFlags
	ErrorFlags            flag.ErrorFlags
}

func NewDedupFlags() DedupFlags {
	return DedupFlags{
		InputHookFlags:        &flag.InputHookFlags{},
		OutputHookFlags:       &flag.OutputHookFlags{},
		WarcWriterConfigFlags: &flag.WarcWriterConfigFlags{},
	}
}

func (f DedupFlags) AddFlags(cmd *cobra.Command) {
	f.WarcFileFlags.AddFlags(cmd)
	cmd.Flags().Lookup(flag.Force).Usage = "report gaps at WARC boundaries and reject lossy output. Repair the input first"
	f.InputHookFlags.AddFlags(cmd)
	f.OutputHookFlags.AddFlags(cmd)
	f.FileWalkerFlags.AddFlags(cmd)
	f.WarcWriterConfigFlags.AddFlags(cmd)
	f.UtilFlags.AddFlags(cmd)
	cmd.Flags().Bool("add-missing-digests", false, "calculate absent digest labels before checking donor eligibility")
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.IndexFlags.AddFlags(cmd)
	f.ConcurrencyFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)

	flags := cmd.Flags()
	flags.String(BufferMaxMem, "1MB", BufferMaxMemHelp)
	flags.StringP(DedupSizeGain, "g", "2KB", DedupSizeGainHelp)
	flags.String(MinIndexDiskFree, "1MB", MinIndexDiskFreeHelp)
	flags.StringSlice(RecordTypes, []string{"response", "resource"}, RecordTypesHelp)
	flags.Bool(Deterministic, false, DeterministicHelp)
}

func (f DedupFlags) BufferMaxMem() (bytesize.Size, error) {
	return flag.SizeValue(BufferMaxMem)
}

func (f DedupFlags) DedupSizeGain() (bytesize.Size, error) {
	return flag.SizeValue(DedupSizeGain)
}

func (f DedupFlags) MinIndexDiskFree() (bytesize.Size, error) {
	return flag.SizeValue(MinIndexDiskFree)
}

func (f DedupFlags) RecordTypes() []string {
	return viper.GetStringSlice(RecordTypes)
}

func (f DedupFlags) Deterministic() bool {
	return viper.GetBool(Deterministic)
}

func (f DedupFlags) ToDedupOptions() (_ *DedupOptions, err error) {
	bufferSize, err := f.BufferMaxMem()
	if err != nil {
		return nil, err
	}
	minimumGain, err := f.DedupSizeGain()
	if err != nil {
		return nil, err
	}
	indexFree, err := f.MinIndexDiskFree()
	if err != nil {
		return nil, err
	}
	warcFree, err := f.UtilFlags.MinFreeDisk()
	if err != nil {
		return nil, err
	}

	var recordTypes []gowarc.RecordType
	for _, rt := range f.RecordTypes() {
		recordType := stringToRecordType(rt)
		if recordType == gowarc.Revisit {
			return nil, fmt.Errorf("revisit records cannot be deduplicated")
		}
		if recordType == 0 {
			return nil, fmt.Errorf("invalid record type: %s", rt)
		}
		recordTypes = append(recordTypes, stringToRecordType(rt))
	}

	concurrency := f.ConcurrencyFlags.Concurrency()
	deterministic := f.Deterministic()
	if deterministic {
		concurrency = 1
	}

	warcRecordOptions := []gowarc.WarcRecordOption{
		gowarc.WithBufferMaxMemBytes(int64(bufferSize)),
	}
	warcRecordOptions = append(warcRecordOptions, f.WarcRecordOptionFlags.FullReadOptions()...)

	addMissing := viper.GetBool("add-missing-digests")
	if addMissing {
		// Dedup verifies existing labels before adding missing digests.
		// Keep both operations under its own eligibility checks.
		warcRecordOptions = append(warcRecordOptions, gowarc.WithAddMissingDigest(false), gowarc.WithFixDigest(false))
	}

	fileList, err := flag.ReadSrcFileList(f.FileWalkerFlags.SrcFileListFlags.SrcFileList())
	if err != nil {
		return nil, fmt.Errorf("failed to read from source file: %w", err)
	}

	openInputFileHook, err := f.InputHookFlags.ToOpenInputFileHook()
	if err != nil {
		return nil, fmt.Errorf("failed to create open input file hook: %w", err)
	}

	closeInputFileHook, err := f.InputHookFlags.ToCloseInputFileHook()
	if err != nil {
		return nil, fmt.Errorf("failed to create close input file hook: %w", err)
	}

	o := &DedupOptions{
		// Keep existing checkpoints compatible with runs that had repair disabled.
		readProfile: fmt.Sprintf("%s;force=%t;repair=false;add-digests=%t;types=%v;gain=%d",
			f.WarcRecordOptionFlags.PreservationProfile(), f.WarcFileFlags.Force(), addMissing, recordTypes, minimumGain),
		Paths:              fileList,
		addMissingDigests:  addMissing,
		Force:              f.WarcFileFlags.Force(),
		policy:             warc.Policy{Strict: f.WarcRecordOptionFlags.StrictValidation()},
		Concurrency:        concurrency,
		MinimumSizeGain:    minimumGain,
		MinWARCDiskFree:    warcFree,
		MinIndexDiskFree:   indexFree,
		ContinueOnError:    f.ErrorFlags.ContinueOnError(),
		RecordTypes:        recordTypes,
		WarcRecordOptions:  warcRecordOptions,
		Deterministic:      deterministic,
		OpenInputFileHook:  openInputFileHook,
		CloseInputFileHook: closeInputFileHook,
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()

	o.WarcWriterConfig, err = f.WarcWriterConfigFlags.ToWarcWriterConfig()
	if err != nil {
		return nil, err
	}

	o.DigestIndex, err = f.IndexFlags.ToDigestIndex()
	if err != nil {
		return nil, fmt.Errorf("failed to create digest index: %w", err)
	}
	if f.IndexFlags.KeepIndex() {
		o.FileIndex, err = f.IndexFlags.ToFileIndex()
		if err != nil {
			return nil, fmt.Errorf("failed to create file index: %w", err)
		}
	}

	o.FileWalker, err = f.FileWalkerFlags.ToFileWalker()
	if err != nil {
		return nil, fmt.Errorf("failed to create file walker: %w", err)
	}
	return o, nil
}

func NewCmdDedup() *cobra.Command {
	flags := NewDedupFlags()

	var cmd = &cobra.Command{
		Use:   "dedup FILE/DIR ...",
		Short: "Deduplicate WARC files",
		Long: `Deduplicate WARC files.

Use --add-missing-digests to calculate absent labels during this pass.
Only selected records with verified payload digests are eligible for deduplication.
Records with unparsed content or missing target URIs are copied without deduplication.
Use the output only after dedup exits successfully, including output copied by hooks.
If the run fails or is interrupted, discard its output and rerun with fresh output and indexes.
Use warc audit COLLECTION to verify revisit targets in existing output.`,
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			o, err := flags.ToDedupOptions()
			if err != nil {
				return err
			}
			defer func() {
				runErr = errors.Join(runErr, o.Close())
			}()
			if err := o.Complete(cmd, args); err != nil {
				return err
			}
			if err := o.Validate(); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return o.Run(cmd.Context())
		},
		ValidArgsFunction: flag.SuffixCompletionFn,
	}

	flags.AddFlags(cmd)

	return cmd
}

func (o *DedupOptions) Complete(cmd *cobra.Command, args []string) error {
	o.Paths = append(o.Paths, args...)
	if o.Deterministic {
		sort.Strings(o.Paths)
	}

	return nil
}

func (o *DedupOptions) Validate() error {
	if o.WarcWriterConfig.OutDir == "" {
		return errors.New("missing output directory")
	}
	if len(o.Paths) == 0 {
		return errors.New("missing file or directory name")
	}
	if len(o.RecordTypes) == 0 {
		return errors.New("missing record type(s)")
	}
	return nil
}

type fileResult struct {
	path   string
	result stat.Result
	source string
}

// Run processes the inputs and publishes the output before recording progress.
// The caller must close the options after Run returns.
func (o *DedupOptions) Run(ctx context.Context) error {
	if err := o.DigestIndex.BeginOutputRun(); err != nil {
		return err
	}
	o.runStarted = true
	o.WarcWriterConfig.FileWriterOptions = append(o.WarcWriterConfig.FileWriterOptions, gowarc.WithFlush(true))
	done := make(chan struct{})
	var processingErr error
	var processed []fileResult

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	finishOutput, err := o.WarcWriterConfig.PrepareOutput(ctx, o.FileWalker)
	if err != nil {
		return err
	}
	results := make(chan fileResult)
	go func() {
		defer close(done)

		stats := stat.NewStats()
		defer func() {
			slog.Info("Total", "errors", stats.Errors, stats.WarningAttrs(), "files", stats.Files, "records", stats.Records, "duplicates", stats.Duplicates)
		}()

		for item := range results {
			result := item.result
			slog := slog.With("path", item.path)
			for _, err := range result.Errors() {
				if processingErr == nil || diskspace.Exhausted(err) {
					processingErr = fmt.Errorf("%s: %w", item.path, err)
				}
				if recordErr, ok := errors.AsType[warc.RecordError](err); ok {
					slog.Error("Validation error", "error", recordErr.Error(), recordErr.OffsetAttr(), recordErr.DiagnosticAttrs())
				} else {
					slog.Error("Validation error", "error", err.Error())
				}
			}
			slog.Info("Deduplicated file", "errors", result.ErrorCount(), result.WarningCounts().WarningAttrs(), "records", result.Records(), "duplicates", result.Duplicates())
			stats.Merge(result)
			if item.source != "" {
				processed = append(processed, item)
			}
		}
		if stats.Errors > 0 && processingErr == nil {
			processingErr = errors.New("processing completed with errors")
		}
	}()

	// Stop scheduling on an input failure while already-started inputs finish.
	walkCtx, stopWalk := context.WithCancel(ctx)
	defer stopWalk()
	workerPool := workerpool.New(walkCtx, o.Concurrency)
	o.FileWalker.WaitForReaders = workerPool.Wait

	// Warn when file descriptor limit is below recommended value
	if err := checkFileDescriptorLimit(badgerRecommendedMaxFileDescr); err != nil {
		slog.Warn(err.Error())
	}

	walkErr := o.FileWalker.WalkInputs(walkCtx, o.Paths, o.ContinueOnError, func(fs afero.Fs, path string) error {
		return workerPool.Submit(func() {
			result, err := o.handleFileWithCheckpoint(ctx, fs, path)
			if err == filewalker.ErrSkipFile {
				return
			}
			if err != nil {
				if diskspace.Exhausted(err) {
					cancel()
				} else if !o.ContinueOnError {
					stopWalk()
				}
				if result.result == nil {
					result.result = stat.NewResult(path)
				}
				result.result.AddError(err)
			}

			result.path = path
			results <- result
		})
	})
	if diskspace.Exhausted(walkErr) {
		cancel()
	}
	workerPool.CloseWait()
	close(results)
	<-done
	runErr := errors.Join(walkErr, processingErr, ctx.Err())
	if err := errors.Join(runErr, finishOutput(runErr == nil)); err != nil {
		return err
	}
	for _, result := range processed {
		if err := o.FileIndex.SaveVersionedFileStats(result.source, result.result, []byte(o.readProfile)); err != nil {
			return err
		}
	}
	if len(processed) > 0 {
		if err := o.FileIndex.Sync(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o.runSucceeded = true
	return nil
}

func (o *DedupOptions) handleFileWithCheckpoint(ctx context.Context, fs afero.Fs, path string) (fileResult, error) {
	var source string
	if o.FileIndex != nil {
		var err error
		source, err = filewalker.SourceLocator(fs, path)
		if err != nil {
			return fileResult{}, err
		}
		cached, profile, err := o.FileIndex.GetFileStatsWithVersion(source)
		if err != nil {
			return fileResult{}, err
		}
		if cached != nil && string(profile) != o.readProfile {
			return fileResult{}, errors.New("dedup checkpoint has incompatible read settings, use a fresh index and output directory")
		}
		if cached != nil {
			return fileResult{result: cached}, nil
		}
	}
	if err := checkDiskSpace(o.WarcWriterConfig.OutDir, o.MinWARCDiskFree); err != nil {
		return fileResult{}, err
	}
	if err := checkDiskSpace(o.DigestIndex.GetDir(), o.MinIndexDiskFree); err != nil {
		return fileResult{}, err
	}
	result, err := o.handleFile(ctx, fs, path)
	return fileResult{result: result, source: source}, err
}

func checkDiskSpace(path string, minimum bytesize.Size) error {
	if minimum <= 0 {
		return nil
	}
	free, err := diskspace.Free(path)
	if err != nil {
		return fmt.Errorf("get free space at %q: %w", path, err)
	}
	if free < int64(minimum) {
		return fmt.Errorf("not enough free space at %q: %d bytes available, %d required", path, free, minimum)
	}
	return nil
}

func (o *DedupOptions) handleFile(ctx context.Context, fs afero.Fs, path string) (stat.Result, error) {
	var finish func(bool) error
	started := false
	result, err := filewalker.PrePostHookContext(ctx, fs, path, o.OpenInputFileHook, o.CloseInputFileHook, func(fs afero.Fs, path string) (stat.Result, error) {
		started = true
		return o.readFile(ctx, fs, path, func(date time.Time) (warcwriterconfig.Writer, error) {
			writer, done, e := o.WarcWriterConfig.WriterForInput(ctx, path, date)
			finish = done
			return writer, e
		})
	})
	if !started && err == filewalker.ErrSkipFile && ctx.Err() == nil {
		return result, err
	}
	err = errors.Join(err, ctx.Err())
	if finish != nil {
		err = errors.Join(err, finish(err == nil))
	}
	return result, err
}

func (o *DedupOptions) readFile(ctx context.Context, fs afero.Fs, path string, getWriter func(time.Time) (warcwriterconfig.Writer, error)) (result stat.Result, err error) {
	result = stat.NewResult(path)

	file, err := fs.Open(path)
	if err != nil {
		return nil, err
	}

	warcReader, err := warc.NewReader(file, 0, o.Force, false, o.WarcRecordOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create warc file reader: %w", errors.Join(err, file.Close()))
	}
	defer func() { err = errors.Join(err, warcReader.Close()) }()

	var writer warcwriterconfig.Writer

	var gap error
	records := warc.ProcessRecords(ctx, warcReader.Records(), func(rec gowarc.Record, finding error) {
		if _, ok := errors.AsType[*gowarc.SkippedBytesError](finding); ok {
			gap = fmt.Errorf("repair input before deduplication: %w", finding)
			return
		}
		warc.ReportRecovery(rec, result, finding)
	}, nil)
	for record, err := range records {
		if gap != nil {
			return result, errors.Join(gap, err, record.Close())
		}
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}

		if e := ctx.Err(); e != nil {
			return result, errors.Join(e, record.Close())
		}
		if writer == nil || !o.WarcWriterConfig.OneToOneWriter {
			warcDate, err := record.WarcRecord.WarcHeader().GetTime(gowarc.WarcDate)
			if err != nil {
				return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
			}
			writer, err = getWriter(warcDate)
			if err != nil {
				return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
			}
		}
		err = o.handleRecord(writer, record, result)
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}
		result.IncrRecords()
	}

	return result, nil
}

func (o *DedupOptions) handleRecord(writer warcwriterconfig.Writer, record gowarc.Record, result stat.Result) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, record.Close()) }()

	warcRecord := record.WarcRecord
	valid, err := o.prepareRecord(record, result)
	if err != nil {
		return err
	}
	if !valid {
		return writeRecord(writer, warcRecord)
	}
	digest, err := o.dedupDigest(record, result)
	if err != nil {
		return err
	}
	if digest == "" {
		return writeRecord(writer, warcRecord)
	}
	profile := getRevisitProfile(warcRecord)
	if profile == "" {
		return writeRecord(writer, warcRecord)
	}

	candidate, err := warcRecord.CreateRevisitRef(profile)
	if diskspace.Exhausted(err) {
		return err
	}
	if err != nil {
		result.AddError(warc.ErrorFrom(record, fmt.Errorf("error creating revisit ref: %w", err)))
		return writeRecord(writer, warcRecord)
	}
	donor, err := o.DigestIndex.ClaimDonor(digest, candidate)
	if err != nil {
		return err
	}
	if !o.canRevisit(warcRecord, candidate, donor) {
		return writeRecord(writer, warcRecord)
	}
	revisit, err := warcRecord.ToRevisitRecord(donor)
	if diskspace.Exhausted(err) {
		return err
	}
	if err != nil {
		result.AddError(warc.ErrorFrom(record, err))
		return writeRecord(writer, warcRecord)
	}
	defer func() { resultErr = errors.Join(resultErr, revisit.Close()) }()
	err = writeRecord(writer, revisit)
	if err == nil {
		result.IncrDuplicates()
	}
	return err
}

func (o *DedupOptions) prepareRecord(record gowarc.Record, result stat.Result) (bool, error) {
	warcRecord := record.WarcRecord
	unparsed := warc.RawFallback(record.Validation)
	if !unparsed && warc.UnparsedHTTP(warcRecord) {
		warc.ReportRecovery(record, result, warc.ErrorFrom(record, &gowarc.RawBlockFallbackError{Err: errors.New("unparsed HTTP block retained")}))
		unparsed = true
	}
	if !unparsed && len(record.Validation) == 0 && o.addMissingDigests {
		switch err := addMissingDigests(warcRecord); err {
		case nil:
		case errMalformedPayload:
			warc.ReportRecovery(record, result, warc.ErrorFrom(record, &gowarc.RawBlockFallbackError{Err: err}))
			unparsed = true
		default:
			return false, err
		}
	}
	if unparsed || len(record.Validation) > 0 {
		warc.ReportValidation(record, func(issue error) { o.policy.Report(record, result, issue) })
		return false, nil
	}
	return true, nil
}

func (o *DedupOptions) dedupDigest(record gowarc.Record, result stat.Result) (string, error) {
	warcRecord := record.WarcRecord
	if !slices.Contains(o.RecordTypes, warcRecord.Type()) || !warcRecord.WarcHeader().Has(gowarc.WarcTargetURI) {
		return "", nil
	}
	digest, err := getDigest(warcRecord)
	if diskspace.Exhausted(err) || errors.Is(err, warcdigest.ErrRead) {
		return "", err
	}
	if err != nil {
		result.AddError(warc.ErrorFrom(record, err))
	}
	return digest, nil
}

func (o *DedupOptions) canRevisit(warcRecord gowarc.WarcRecord, candidate, donor *gowarc.RevisitRef) bool {
	// Overlapping input files can contain copies of the same record.
	if donor == nil || (candidate.TargetRecordId != "" && donor.TargetRecordId == candidate.TargetRecordId) {
		return false
	}
	if block, ok := warcRecord.Block().(gowarc.HttpBlock); ok && block.HasTrailers() {
		return false
	}
	return int64(revisitRefSize(donor)) < warc.StoredBodyLength(warcRecord)-int64(o.MinimumSizeGain)
}

func writeRecord(writer warcwriterconfig.Writer, warcRecord gowarc.WarcRecord) error {
	_, err := writer.Write(warcRecord)
	return err
}

// getRevisitProfile returns the revisit profile for a record
func getRevisitProfile(warcRecord gowarc.WarcRecord) string {
	switch warcRecord.Version() {
	case gowarc.V1_0:
		return gowarc.ProfileIdenticalPayloadDigestV1_0
	case gowarc.V1_1:
		return gowarc.ProfileIdenticalPayloadDigestV1_1
	default:
		return ""
	}
}

var errMalformedPayload = errors.New("cannot determine HTTP payload digest: malformed chunk framing")

func addMissingDigests(r gowarc.WarcRecord) error {
	h := r.WarcHeader()
	if h.Has(gowarc.WarcBlockDigest) && h.Has(gowarc.WarcPayloadDigest) {
		return nil
	}
	if err := r.Block().Cache(); err != nil {
		return err
	}
	if !h.Has(gowarc.WarcBlockDigest) {
		h.Set(gowarc.WarcBlockDigest, r.Block().BlockDigest())
	}
	if h.Has(gowarc.WarcPayloadDigest) || h.Has(gowarc.WarcSegmentNumber) || r.Type() == gowarc.Revisit {
		return nil
	}
	if block, ok := r.Block().(gowarc.PayloadBlock); ok {
		digest := block.PayloadDigest()
		if digest == "" {
			return errMalformedPayload
		}
		h.Set(gowarc.WarcPayloadDigest, digest)
	} else if r.Type() == gowarc.Resource {
		h.Set(gowarc.WarcPayloadDigest, r.Block().BlockDigest())
	}
	return nil
}

// getDigest produces a donor key only for a complete, verified payload.
func getDigest(r gowarc.WarcRecord) (string, error) {
	h := r.WarcHeader()
	if h.Has(gowarc.WarcTruncated) {
		return "", nil
	}
	for _, field := range *h {
		if strings.HasPrefix(strings.ToLower(field.Name), "warc-segment-") {
			return "", nil
		}
	}
	label := h.Get(gowarc.WarcPayloadDigest)
	if label == "" {
		return "", nil
	}
	block := r.Block()
	switch r.Type() {
	case gowarc.Response:
		if _, ok := block.(gowarc.HttpResponseBlock); !ok {
			return "", nil
		}
	case gowarc.Resource:
	default:
		return "", nil
	}
	if err := block.Cache(); err != nil {
		return "", errors.Join(warcdigest.ErrRead, err)
	}
	if n, err := r.ContentLength(); err != nil || n != block.Size() {
		return "", errors.New("invalid content length")
	}
	switch block := block.(type) {
	case gowarc.PayloadBlock:
		if !warcdigest.Equal(label, block.PayloadDigest()) {
			return "", errors.New("payload digest mismatch")
		}
	default:
		raw, err := block.RawBytes()
		if err != nil {
			return "", errors.Join(warcdigest.ErrRead, err)
		}
		if err := warcdigest.Verify(label, raw); err != nil {
			return "", err
		}
	}
	// pywb's local CDX resolver compares the literal labels on the two records.
	return r.Type().String() + "/" + label, nil
}

func revisitRefSize(revisitReference *gowarc.RevisitRef) int {
	length := 0
	if revisitReference.TargetRecordId != "" {
		length += len(gowarc.WarcRefersTo) + len(revisitReference.TargetRecordId)
	}
	if revisitReference.Profile != "" {
		length += len(gowarc.WarcProfile) + len(revisitReference.Profile)
	}
	if revisitReference.TargetUri != "" {
		length += len(gowarc.WarcRefersToTargetURI) + len(revisitReference.TargetUri)
	}
	if revisitReference.TargetDate != "" {
		length += len(gowarc.WarcRefersToDate) + len(revisitReference.TargetDate)
	}
	return length
}

func stringToRecordType(rt string) gowarc.RecordType {
	switch rt {
	case "warcinfo":
		return gowarc.Warcinfo
	case "response":
		return gowarc.Response
	case "resource":
		return gowarc.Resource
	case "request":
		return gowarc.Request
	case "metadata":
		return gowarc.Metadata
	case "revisit":
		return gowarc.Revisit
	case "conversion":
		return gowarc.Conversion
	case "continuation":
		return gowarc.Continuation
	default:
		return 0
	}
}
