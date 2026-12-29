// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filter"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/workerpool"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	CalculateHash     = "calculate-hash"
	CalculateHashHelp = `calculate hash of output file. The hash is made available to the close output file hook as WARC_HASH. Valid values: md5, sha1, sha256, sha512`
)

type ValidateOptions struct {
	paths              []string
	policy             warc.Policy
	outputDir          string
	concurrency        int
	recordNum          int
	recordCount        int
	offset             int64
	force              bool
	sequentialGzip     bool
	hashFunction       string
	FileIndex          *index.FileIndex
	filter             *filter.RecordFilter
	FileWalker         *filewalker.FileWalker
	continueOnError    bool
	warcRecordOptions  []gowarc.WarcRecordOption
	openInputFileHook  hooks.OpenInputFileHook
	closeInputFileHook hooks.CloseInputFileHook
}

type validationProfile struct {
	ReadProfile    string
	SequentialGzip bool
	Force          bool
	RecordNumber   int
	RecordLimit    int
	Offset         int64
	HashAlgorithm  string
	ResponseCode   string
	RecordIDs      []string
	RecordTypes    []string
	MIMETypes      []string
}

func NewValidateFlags() ValidateFlags {
	return ValidateFlags{
		OutputHookFlags: &flag.OutputHookFlags{},
		InputHookFlags:  &flag.InputHookFlags{},
	}
}

// Close releases the resources owned by the options. Call it after Run returns.
// Repeated calls are safe; Close must not run concurrently with Run or itself.
func (o *ValidateOptions) Close() error {
	var err error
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

type ValidateFlags struct {
	IndexFlags            flag.IndexFlags
	OutputHookFlags       *flag.OutputHookFlags
	InputHookFlags        *flag.InputHookFlags
	FileWalkerFlags       flag.FileWalkerFlags
	FilterFlags           flag.FilterFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	ConcurrencyFlags      flag.ConcurrencyFlags
	ErrorFlags            flag.ErrorFlags
	WarcIteratorFlags     flag.WarcIteratorFlags
}

func (f ValidateFlags) AddFlags(cmd *cobra.Command) {
	f.FileWalkerFlags.AddFlags(cmd)
	f.FilterFlags.AddFlags(cmd)
	f.IndexFlags.AddFlags(cmd)
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.WarcRecordOptionFlags.AddLegacyFlag(cmd, "warn instead of failing for verified chunked HTTP digests that include framing")
	f.InputHookFlags.AddFlags(cmd)
	f.ConcurrencyFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddSequentialGzip(cmd)

	cmd.Flags().String(CalculateHash, "", CalculateHashHelp)
}

func (f ValidateFlags) OutputDir() string {
	return viper.GetString(flag.OutputDir)
}

func (f ValidateFlags) HashFunction() string {
	return viper.GetString(CalculateHash)
}

func (f ValidateFlags) ToOptions() (_ *ValidateOptions, err error) {
	legacy, err := f.WarcRecordOptionFlags.LegacyMode()
	if err != nil {
		return nil, err
	}
	filter, err := f.FilterFlags.ToFilter()
	if err != nil {
		return nil, fmt.Errorf("failed to create filter: %w", err)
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

	o := &ValidateOptions{
		paths:              fileList,
		policy:             warc.Policy{Strict: f.WarcRecordOptionFlags.StrictValidation()},
		continueOnError:    f.ErrorFlags.ContinueOnError(),
		filter:             filter,
		hashFunction:       f.HashFunction(),
		concurrency:        f.ConcurrencyFlags.Concurrency(),
		outputDir:          f.OutputDir(),
		recordNum:          f.WarcIteratorFlags.RecordNum(),
		recordCount:        f.WarcIteratorFlags.Limit(),
		force:              f.WarcIteratorFlags.Force(),
		sequentialGzip:     f.WarcIteratorFlags.SequentialGzip(),
		offset:             f.WarcIteratorFlags.Offset(),
		warcRecordOptions:  append(f.WarcRecordOptionFlags.FullReadOptions(), gowarc.WithLegacyChunkedDigest(legacy)),
		openInputFileHook:  openInputFileHook,
		closeInputFileHook: closeInputFileHook,
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()

	if f.IndexFlags.KeepIndex() {
		o.FileIndex, err = f.IndexFlags.ToFileIndex()
		if err != nil {
			return nil, fmt.Errorf("failed to create file index: %w", err)
		}
		profile, err := json.Marshal(validationProfile{
			ReadProfile:    fmt.Sprintf("%s;legacy=%t", f.WarcRecordOptionFlags.PreservationProfile(), legacy),
			SequentialGzip: o.sequentialGzip,
			Force:          o.force,
			RecordNumber:   o.recordNum,
			RecordLimit:    o.recordCount,
			Offset:         o.offset,
			HashAlgorithm:  o.hashFunction,
			ResponseCode:   f.FilterFlags.ResponseCode(),
			RecordIDs:      f.FilterFlags.RecordId(),
			RecordTypes:    f.FilterFlags.RecordType(),
			MIMETypes:      f.FilterFlags.MimeType(),
		})
		if err != nil {
			return nil, err
		}
		o.FileIndex.SetValidationProfile(string(profile))
	}

	o.FileWalker, err = f.FileWalkerFlags.ToFileWalker()
	if err != nil {
		return nil, fmt.Errorf("failed to create file walker: %w", err)
	}
	return o, nil
}

func NewCmdValidate() *cobra.Command {
	flags := NewValidateFlags()

	var cmd = &cobra.Command{
		Use:   "validate FILE/DIR ...",
		Short: "Validate WARC files",
		Long: `Validate archive structure and applicable digests. Normal validation requires
a usable WARC-Type, WARC-Record-ID, WARC-Date and Content-Length. Descriptive
and relationship defects, including a missing target, produce warnings.
A complete block with unparseable embedded content produces a warning.
A stored payload digest that could not be checked produces a separate warning.
Warnings alone return 0. Validation errors and incomplete scans return 1.
Use --strict to reject metadata defects and embedded parse failures.
--lenient skips checks including digest verification and is unsuitable for integrity validation.`,
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			o, err := flags.ToOptions()
			if err != nil {
				return err
			}
			defer func() { runErr = errors.Join(runErr, o.Close()) }()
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

	flags.AddFlags(cmd)

	return cmd
}

func (o *ValidateOptions) Complete(cmd *cobra.Command, args []string) error {
	o.paths = append(o.paths, args...)
	return nil
}

func (o *ValidateOptions) Validate() error {
	if len(o.paths) == 0 {
		return errors.New("missing file or directory name")
	}
	return nil
}

// Run processes the inputs and waits for workers to finish.
// The caller must close the options after Run returns.
func (o *ValidateOptions) Run(ctx context.Context) (runErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var processingErr error

	defer func() {
		<-done
		runErr = errors.Join(runErr, processingErr, ctx.Err())
	}()

	type scan struct {
		result stat.Result
		err    error
	}
	results := make(chan scan)
	go func() {
		defer close(done)

		stats := stat.NewStats()
		var incomplete int
		defer func() {
			slog.Info("Total", "files", stats.Files, "errors", stats.Errors, stats.WarningAttrs(), "records", stats.Records, "incomplete", incomplete, "legacyChunkedDigests", stats.Legacy)
		}()

		for item := range results {
			result := item.result
			slog := slog.With("path", result.Name())
			message := "Validated file"
			if item.err != nil {
				incomplete++
				message = "Incomplete validation scan"
				if processingErr == nil || diskspace.Exhausted(item.err) {
					processingErr = fmt.Errorf("%s: %w", result.Name(), item.err)
				}
			}
			for _, err := range result.Errors() {
				if diskspace.Exhausted(err) {
					processingErr = fmt.Errorf("%s: %w", result.Name(), err)
				}
				if recordErr, ok := errors.AsType[warc.RecordError](err); ok {
					slog.Error("Validation error", "error", recordErr.Error(), recordErr.OffsetAttr(), recordErr.DiagnosticAttrs())
				} else {
					slog.Error("Validation error", "error", err.Error())
				}
			}
			slog.Info(message, "errors", result.ErrorCount(), result.WarningCounts().WarningAttrs(), "records", result.Records(), "legacyChunkedDigests", result.Legacy())
			stats.Merge(result)
		}
		if stats.Errors > 0 && processingErr == nil {
			processingErr = errors.New("processing completed with errors")
		}
	}()
	defer close(results)

	workerPool := workerpool.New(ctx, o.concurrency)
	o.FileWalker.WaitForReaders = workerPool.Wait
	defer workerPool.CloseWait()

	walkErr := o.FileWalker.WalkInputs(ctx, o.paths, o.continueOnError, func(fs afero.Fs, path string) error {
		return workerPool.Submit(func() {
			result, err := filewalker.ValidateWithCheckpoint(ctx, fs, path, o.openInputFileHook, o.closeInputFileHook, o.FileIndex, func(fs afero.Fs, path string) (stat.Result, error) { return o.handleFile(ctx, fs, path) })
			if errors.Is(err, filewalker.ErrSkipFile) && !diskspace.Exhausted(err) {
				return
			} else if err != nil {
				if !o.continueOnError || diskspace.Exhausted(err) {
					cancel()
				}
				if result == nil {
					result = stat.NewResult(path)
				}
				result.AddError(err)
			}

			results <- scan{result: result, err: err}
		})
	})
	if diskspace.Exhausted(walkErr) {
		cancel()
	}
	return walkErr
}

func (o *ValidateOptions) handleFile(ctx context.Context, fs afero.Fs, path string) (_ stat.Result, resultErr error) {
	result := stat.NewResult(path)

	file, err := fs.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	if o.offset != 0 {
		if _, err := file.Seek(o.offset, io.SeekStart); err != nil {
			return result, fmt.Errorf("seek to byte offset %d: %w", o.offset, err)
		}
	}
	countingReader := NewCountingReader(file, o.hashFunction)
	defer func() {
		result.SetHash(countingReader.Hash())
	}()

	warcFileReader, err := warc.NewReader(countingReader, o.offset, o.force, o.sequentialGzip, o.warcRecordOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create warc file reader: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, warcFileReader.Close()) }()

	raw := warc.ProcessRecords(ctx, warcFileReader.Records(), func(rec gowarc.Record, issue error) { warc.ReportRecovery(rec, result, issue) }, nil)
	records := warc.Compose(raw, o.filter, o.recordNum, o.recordCount)
	for record, err := range records {
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}

		result.IncrRecords()
		warc.ReportValidation(record, func(issue error) {
			if legacy, ok := errors.AsType[*gowarc.LegacyChunkedDigestError](issue); ok {
				result.IncrLegacy()
				warc.Warn(result, warc.ErrorFrom(record, legacy), "legacy-chunked-digest")
				return
			}
			o.policy.Report(record, result, issue)
		})
		if err := record.Close(); err != nil {
			return result, err
		}
	}
	return result, nil
}
