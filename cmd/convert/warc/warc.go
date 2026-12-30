// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/convert/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
)

type ConvertWarcOptions struct {
	tail               conversion.TailPolicy
	policy             warc.Policy
	preserveVersion    bool
	only               flag.RepairSelection
	Paths              []string
	Concurrency        int
	MinWARCDiskFree    bytesize.Size
	Repair             bool
	ContinueOnError    bool
	Offset             int64
	RecordNum          int
	RecordCount        int
	Force              bool
	SequentialGzip     bool
	WarcRecordOptions  []gowarc.WarcRecordOption
	builderOptions     []gowarc.WarcRecordOption
	verifyOptions      []gowarc.WarcRecordOption
	readProfile        string
	WarcWriterConfig   *warcwriterconfig.WarcWriterConfig
	FileWalker         *filewalker.FileWalker
	FileIndex          *index.FileIndex
	OpenInputFileHook  hooks.OpenInputFileHook
	CloseInputFileHook hooks.CloseInputFileHook
}

// Close releases the resources owned by the options. Call it after Run returns.
// Repeated calls are safe; Close must not run concurrently with Run or itself.
func (o *ConvertWarcOptions) Close() error {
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
	return err
}

type ConvertWarcFlags struct {
	FileWalkerFlags       flag.FileWalkerFlags
	IndexFlags            flag.IndexFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	WarcWriterConfigFlags *flag.WarcWriterConfigFlags
	OutputHookFlags       *flag.OutputHookFlags
	InputHookFlags        *flag.InputHookFlags
	WarcIteratorFlags     flag.WarcIteratorFlags
	UtilFlags             flag.UtilFlags
	repair                bool
	ConcurrencyFlags      flag.ConcurrencyFlags
	ErrorFlags            flag.ErrorFlags
}

func NewConvertWarcFlags() ConvertWarcFlags {
	return ConvertWarcFlags{
		OutputHookFlags:       &flag.OutputHookFlags{},
		InputHookFlags:        &flag.InputHookFlags{},
		WarcWriterConfigFlags: &flag.WarcWriterConfigFlags{},
	}
}

func (f ConvertWarcFlags) AddFlags(cmd *cobra.Command) {
	conversion.AddTailFlag(cmd)
	f.FileWalkerFlags.AddFlags(cmd, flag.WithDefaultSuffixes([]string{".warc", ".warc.gz"}))
	f.IndexFlags.AddFlags(cmd)
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.WarcWriterConfigFlags.AddFlags(cmd)
	f.OutputHookFlags.AddFlags(cmd)
	f.InputHookFlags.AddFlags(cmd)
	f.UtilFlags.AddFlags(cmd)
	if f.repair {
		flag.AddOnlyFlag(cmd)
	}
	f.ConcurrencyFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddSequentialGzip(cmd)
}

func (f ConvertWarcFlags) ToConvertWarcOptions(cmd *cobra.Command) (_ *ConvertWarcOptions, err error) {
	var only flag.RepairSelection
	if f.repair {
		only, err = flag.ReadSelection(cmd)
		if err != nil {
			return nil, err
		}
	}
	tail, err := conversion.TailFromFlags()
	if err != nil {
		return nil, err
	}
	if len(only) > 0 && (tail != conversion.Reject || f.WarcWriterConfigFlags.WarcVersion() != "preserve") {
		return nil, errors.New("--only requires --warc-version preserve and --incomplete-tail reject")
	}
	diskFree, err := f.UtilFlags.MinFreeDisk()
	if err != nil {
		return nil, err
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

	o := &ConvertWarcOptions{
		Repair:             f.repair,
		policy:             warc.Policy{Strict: f.WarcRecordOptionFlags.StrictValidation()},
		preserveVersion:    f.WarcWriterConfigFlags.WarcVersion() == "preserve",
		only:               only,
		tail:               tail,
		Concurrency:        f.ConcurrencyFlags.Concurrency(),
		MinWARCDiskFree:    diskFree,
		Paths:              fileList,
		RecordNum:          f.WarcIteratorFlags.RecordNum(),
		RecordCount:        f.WarcIteratorFlags.Limit(),
		Force:              f.WarcIteratorFlags.Force(),
		SequentialGzip:     f.WarcIteratorFlags.SequentialGzip(),
		Offset:             f.WarcIteratorFlags.Offset(),
		OpenInputFileHook:  openInputFileHook,
		CloseInputFileHook: closeInputFileHook,
		ContinueOnError:    f.ErrorFlags.ContinueOnError(),
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()

	o.WarcWriterConfig, err = f.WarcWriterConfigFlags.ToWarcWriterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create warc writer config: %w", err)
	}

	o.readProfile = fmt.Sprintf("%s;force=%t;repair=%t;offset=%d;nth=%d;limit=%d",
		f.WarcRecordOptionFlags.PreservationProfile(), o.Force, o.Repair, o.Offset, o.RecordNum, o.RecordCount)
	o.WarcRecordOptions = f.WarcRecordOptionFlags.FullReadOptions()
	o.readProfile += fmt.Sprintf(";sequential-gzip=%t", o.SequentialGzip)
	o.readProfile += ";tail=" + string(tail)
	if o.Repair {
		o.readProfile += fmt.Sprintf(";repair-policy=5;version=%s;only=%s", f.WarcWriterConfigFlags.WarcVersion(), only)
		if !f.WarcRecordOptionFlags.StrictValidation() && !f.WarcRecordOptionFlags.LenientValidation() {
			o.configureRepair(o.WarcRecordOptions)
		} else {
			o.WarcRecordOptions = append(repairOptions(), o.WarcRecordOptions...)
			o.WarcRecordOptions = append(o.WarcRecordOptions, gowarc.WithRepairReporting(), gowarc.WithLegacyChunkedDigest(true))
		}
	} else {
		o.readProfile += ";version=" + f.WarcWriterConfigFlags.WarcVersion()
	}
	if tail == conversion.Salvage {
		o.WarcRecordOptions = append(o.WarcRecordOptions, gowarc.WithPartialRecords())
	}
	o.builderOptions = []gowarc.WarcRecordOption{
		gowarc.WithVersion(o.WarcWriterConfig.WarcVersion),
		gowarc.WithBufferTmpDir(f.WarcRecordOptionFlags.TempDir()),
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

func NewCmdConvertWarc() *cobra.Command {
	return newConversion(false)
}

func NewCmdRepair() *cobra.Command { return newConversion(true) }

// Strict and lenient reads apply their validation policies after these repair defaults.
func repairOptions() []gowarc.WarcRecordOption {
	return []gowarc.WarcRecordOption{
		gowarc.WithSyntaxErrorPolicy(gowarc.ErrWarn),
		gowarc.WithSpecViolationPolicy(gowarc.ErrWarn),
		gowarc.WithAddMissingDigest(true),
		// Embedded edits require an explicit selection and a verified candidate.
		gowarc.WithFixSyntaxErrors(false),
		gowarc.WithFixDigest(true),
		gowarc.WithAddMissingContentLength(true),
		gowarc.WithAddMissingRecordId(true),
		gowarc.WithFixContentLength(true),
		gowarc.WithFixWarcFieldsBlockErrors(false),
	}
}

func newConversion(repair bool) *cobra.Command {
	flags := NewConvertWarcFlags()
	flags.repair = repair

	var cmd = &cobra.Command{
		Use:   "warc FILE/DIR ...",
		Short: "Rewrite WARCs with different output settings",
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			if repair && !flag.Explicit(cmd, flag.OutputDir) {
				return errors.New("repair requires --output-dir")
			}
			o, err := flags.ToConvertWarcOptions(cmd)
			if err != nil {
				return err
			}
			defer func() {
				runErr = errors.Join(runErr, o.Close())
			}()
			err = o.Complete(cmd, args)
			if err != nil {
				return err
			}
			err = o.Validate()
			if err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return o.Run(cmd.Context())
		},
		ValidArgsFunction: flag.SuffixCompletionFn,
	}

	cmd.Long = `Rewrite WARC files with the selected output settings, including compression.
Preserve each source record's WARC version by default, including mixed
1.0 and 1.1 inputs. Generated records without a source use 1.1 in preserve
mode. Use --warc-version=1.1 or --warc-version=1.0 to force a version.`
	if repair {
		cmd.Use = "repair FILE/DIR ..."
		cmd.Short = "Correct records using their own bytes"
		cmd.Long = `Preserve each record's WARC version by default. Verified corrections are warnings.
By default repair replaces calculable mismatched digests and fails on unresolved errors.
Use --only=legacy-chunked-digest to correct verified historical labels alone.
With --only, dependent lengths and digests are maintained automatically.
A valid zero-padded length is preserved. Ambiguous boundaries cannot be repaired.
Unresolved validation errors cause exit 1 even outside the selection.
Complete unparsed blocks are retained with a warning. Use --only=syntax
or --only=warc-fields to request embedded line ending repairs.
Validate the output before deduplication.
Use recover for linked donors and revisits.`
	}
	flags.AddFlags(cmd)

	return cmd
}

func (o *ConvertWarcOptions) Complete(cmd *cobra.Command, args []string) error {
	o.Paths = append(o.Paths, args...)
	return nil
}

func (o *ConvertWarcOptions) Validate() error {
	if len(o.Paths) == 0 {
		return errors.New("missing file or directory name")
	}
	return nil
}

// Run processes the inputs and waits for workers to finish.
// The caller must close the options after Run returns.
func (o *ConvertWarcOptions) Run(ctx context.Context) error {
	if o.Repair {
		slog.Info("Starting repair", "only", o.only.String())
	}
	runner := conversion.RunOptions{
		ReadProfile: o.readProfile,
		Repair:      o.Repair,
		Walker:      o.FileWalker,
		Index:       o.FileIndex,
		Writer:      o.WarcWriterConfig,
		Open:        o.OpenInputFileHook,
		Close:       o.CloseInputFileHook,
		Concurrency: o.Concurrency,
		MinimumFree: o.MinWARCDiskFree,
		Continue:    o.ContinueOnError,
	}
	return runner.Run(ctx, o.Paths, o.handleFile)
}

func (o *ConvertWarcOptions) handleFile(ctx context.Context, fs afero.Fs, path string, getWriter conversion.GetWriter) (_ stat.Result, resultErr error) {
	file, err := fs.Open(path)
	if err != nil {
		return nil, err
	}

	warcFileReader, err := warc.NewReader(file, o.Offset, o.Force, o.SequentialGzip, o.WarcRecordOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create warc file reader: %w", errors.Join(err, file.Close()))
	}
	defer func() { resultErr = errors.Join(resultErr, warcFileReader.Close()) }()

	var writer warcwriterconfig.Writer

	result := &conversion.Result{Result: stat.NewResult(path)}

	recovery := conversion.Recovery{Format: "WARC", Policy: o.tail, Builder: o.builderOptions, PreserveVersion: o.preserveVersion, DeferFallback: o.Repair}
	if !o.SequentialGzip {
		recovery.AlignedWARC = file
	}
	warnedRevisit := false
	raw := recovery.Records(ctx, warcFileReader.Records(), path, result)
	records := warc.Compose(raw, nil, o.RecordNum, o.RecordCount)
	for record, err := range records {
		if ctx.Err() != nil {
			return result, errors.Join(err, ctx.Err(), record.Close())
		}
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}

		if o.Repair && o.only.ChangesDigests() && !warnedRevisit && record.WarcRecord.Type() == gowarc.Revisit {
			slog.Warn("Repair does not update linked revisit digests. Use warc recover --verify-payloads on the collection", "path", path)
			warnedRevisit = true
		}
		if writer == nil || !o.WarcWriterConfig.OneToOneWriter {
			warcDate, err := record.WarcRecord.WarcHeader().GetTime(gowarc.WarcDate)
			if err != nil {
				if !o.Repair {
					return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
				}
				// Use the configured date for naming only. Keep the original header.
				warcDate = o.WarcWriterConfig.DefaultTime
			}
			writer, err = getWriter(path, warcDate)
			if err != nil {
				return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
			}
		}
		err = o.handleRecord(writer, record, result, result.Tail == conversion.Salvage)
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}
	}
	return result, nil
}

func (o *ConvertWarcOptions) handleRecord(warcFileWriter warcwriterconfig.Writer, record gowarc.Record, result stat.Result, salvaged bool) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, record.Close()) }()

	warcRecord := record.WarcRecord
	if o.preserveVersion && warcRecord.Version() != gowarc.V1_0 && warcRecord.Version() != gowarc.V1_1 {
		return fmt.Errorf("cannot preserve unsupported WARC version %v", warcRecord.Version())
	}
	if o.verifyOptions != nil && !salvaged {
		return o.selective(warcFileWriter, record, result)
	}
	if o.Repair && !salvaged {
		for _, issue := range record.Validation {
			if syntax, ok := issue.(*gowarc.SyntaxError); ok && !headerLineEnding(syntax) {
				return fmt.Errorf("cannot safely reconstruct WARC header: %w", issue)
			}
		}
	}
	var corrections []*gowarc.RepairedError
	var unresolved []error
	warc.ReportValidation(record, func(issue error) {
		if action, fixed := errors.AsType[*gowarc.RepairedError](issue); o.Repair && fixed {
			corrections = append(corrections, action)
		} else {
			o.policy.Report(record, result, issue)
			unresolved = append(unresolved, issue)
		}
	})
	raw := warc.RawFallback(record.Validation) || warc.UnparsedHTTP(warcRecord)
	if o.Repair && raw && !salvaged {
		if issue := rawFinding(warcRecord, record.Validation); issue != nil {
			warc.ReportRecovery(record, result, warc.ErrorFrom(record, issue))
		}
	} else if o.Repair && salvaged && raw && !warc.RawFallback(record.Validation) {
		result.AddError(warc.ErrorFrom(record, errors.New("unparsed HTTP block retained")))
	}
	// Digest, ID and length corrections use the reader's measured bytes.
	// Reparse changed block contents or a requested version conversion.
	blockEdited := slices.ContainsFunc(corrections, func(c *gowarc.RepairedError) bool {
		return c.Category == gowarc.RepairWarcFields || c.Category == gowarc.RepairSyntax
	})
	if salvaged || raw && warcRecord.Version() == o.WarcWriterConfig.WarcVersion ||
		o.preserveVersion && (raw || !blockEdited) {
		if err := conversion.WriteRecord(warcFileWriter, warcRecord, result); err != nil {
			return err
		}
		reportCorrections(record, result, corrections)
		return nil
	}
	ioReader, err := warcRecord.Block().RawBytes()
	if err != nil {
		return err
	}
	// Rebuild without repair options so validation checks the corrected bytes.
	opts := o.builderOptions
	if o.preserveVersion {
		opts = append(slices.Clip(opts), gowarc.WithVersion(warcRecord.Version()))
	}
	if o.Repair {
		opts = append(slices.Clip(opts), gowarc.WithBlockErrorPolicy(gowarc.ErrWarn))
	}
	if raw {
		opts = append(slices.Clip(opts), gowarc.WithSkipParseBlock(), gowarc.WithAddMissingDigest(false))
	}
	var warcRecordBuilder gowarc.WarcRecordBuilder
	if o.Repair || warcRecord.Type() == 0 {
		warcRecordBuilder = gowarc.NewRecordBuilderFromHeader(warcRecord.WarcHeader(), opts...)
	} else {
		warcRecordBuilder = gowarc.NewRecordBuilder(warcRecord.Type(), opts...)

		for _, warcField := range *warcRecord.WarcHeader() {
			if warcField.Name != gowarc.WarcType {
				warcRecordBuilder.AddWarcHeader(warcField.Name, warcField.Value)
			}
		}
	}
	_, err = warcRecordBuilder.ReadFrom(ioReader)
	if err != nil {
		return errors.Join(err, warcRecordBuilder.Close())
	}
	warcRecord, findings, err := warcRecordBuilder.Build()
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, warcRecord.Close())
	}()
	if o.Repair {
		for _, finding := range findings {
			issue := warc.ErrorFrom(record, finding)
			// Both passes report unchanged input defects. Count each only once.
			if !consumeFinding(unresolved, finding) {
				o.policy.Report(record, result, issue)
			}
		}
	}
	if err := conversion.WriteRecord(warcFileWriter, warcRecord, result); err != nil {
		return err
	}
	reportCorrections(record, result, corrections)
	return nil
}
