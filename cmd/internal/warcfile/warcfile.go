// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcfile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/conversion"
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

type Options struct {
	Tail               conversion.TailPolicy
	Policy             warc.Policy
	PreserveVersion    bool
	Paths              []string
	Concurrency        int
	MinWARCDiskFree    bytesize.Size
	ContinueOnError    bool
	Offset             int64
	RecordNum          int
	RecordCount        int
	Force              bool
	SequentialGzip     bool
	WarcRecordOptions  []gowarc.WarcRecordOption
	BuilderOptions     []gowarc.WarcRecordOption
	ReadProfile        string
	WarcWriterConfig   *warcwriterconfig.WarcWriterConfig
	FileWalker         *filewalker.FileWalker
	FileIndex          *index.FileIndex
	OpenInputFileHook  hooks.OpenInputFileHook
	CloseInputFileHook hooks.CloseInputFileHook
}

// Close releases the resources owned by the options. Call it after Run returns.
// Repeated calls are safe; Close must not run concurrently with Run or itself.
func (o *Options) Close() error {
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

type Flags struct {
	FileWalkerFlags       flag.FileWalkerFlags
	IndexFlags            flag.IndexFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	WarcWriterConfigFlags *flag.WarcWriterConfigFlags
	OutputHookFlags       *flag.OutputHookFlags
	InputHookFlags        *flag.InputHookFlags
	WarcIteratorFlags     flag.WarcIteratorFlags
	UtilFlags             flag.UtilFlags
	ConcurrencyFlags      flag.ConcurrencyFlags
	ErrorFlags            flag.ErrorFlags
}

func NewFlags() Flags {
	return Flags{
		OutputHookFlags:       &flag.OutputHookFlags{},
		InputHookFlags:        &flag.InputHookFlags{},
		WarcWriterConfigFlags: &flag.WarcWriterConfigFlags{},
	}
}

func (f Flags) AddFlags(cmd *cobra.Command) {
	conversion.AddTailFlag(cmd)
	f.FileWalkerFlags.AddFlags(cmd, flag.WithDefaultSuffixes([]string{".warc", ".warc.gz"}))
	f.IndexFlags.AddFlags(cmd)
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.WarcWriterConfigFlags.AddFlags(cmd)
	f.OutputHookFlags.AddFlags(cmd)
	f.InputHookFlags.AddFlags(cmd)
	f.UtilFlags.AddFlags(cmd)
	f.ConcurrencyFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddSequentialGzip(cmd)
}

func (f Flags) Options(tail conversion.TailPolicy) (_ *Options, err error) {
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

	o := &Options{
		Policy:             warc.Policy{Strict: f.WarcRecordOptionFlags.StrictValidation()},
		PreserveVersion:    f.WarcWriterConfigFlags.WarcVersion() == "preserve",
		Tail:               tail,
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

	o.WarcRecordOptions = f.WarcRecordOptionFlags.FullReadOptions()
	o.BuilderOptions = []gowarc.WarcRecordOption{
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

// Profile keeps the original checkpoint field order for existing runs.
func (o *Options) Profile(parser, operation string) string {
	return fmt.Sprintf("%s;force=%t;%s;offset=%d;nth=%d;limit=%d;sequential-gzip=%t;tail=%s",
		parser, o.Force, operation, o.Offset, o.RecordNum, o.RecordCount, o.SequentialGzip, o.Tail)
}

func (o *Options) Complete(cmd *cobra.Command, args []string) error {
	o.Paths = append(o.Paths, args...)
	return nil
}

func (o *Options) Validate() error {
	if len(o.Paths) == 0 {
		return errors.New("missing file or directory name")
	}
	return nil
}

// Execute owns the options until the command and all its workers have stopped.
func (o *Options) Execute(cmd *cobra.Command, args []string, run func(context.Context) error) (err error) {
	defer func() { err = errors.Join(err, o.Close()) }()
	if err := o.Complete(cmd, args); err != nil {
		return err
	}
	if err := o.Validate(); err != nil {
		return err
	}
	cmd.SilenceUsage = true
	return run(cmd.Context())
}

func (o *Options) Runner() conversion.RunOptions {
	return conversion.RunOptions{
		ReadProfile: o.ReadProfile,
		Walker:      o.FileWalker,
		Index:       o.FileIndex,
		Writer:      o.WarcWriterConfig,
		Open:        o.OpenInputFileHook,
		Close:       o.CloseInputFileHook,
		Concurrency: o.Concurrency,
		MinimumFree: o.MinWARCDiskFree,
		Continue:    o.ContinueOnError,
	}
}

// Processor is local to a single file. Handle takes ownership of each selected record.
type Processor struct {
	Handle        func(warcwriterconfig.Writer, gowarc.Record, stat.Result, bool) error
	BeforeRecord  func(gowarc.Record)
	MissingDate   *time.Time
	DeferFallback bool
}

func (o *Options) ProcessFile(ctx context.Context, fs afero.Fs, path string, getWriter conversion.GetWriter, p Processor) (_ stat.Result, resultErr error) {
	file, err := fs.Open(path)
	if err != nil {
		return nil, err
	}

	opts := o.WarcRecordOptions
	if o.Tail == conversion.Salvage {
		opts = append(slices.Clip(opts), gowarc.WithPartialRecords())
	}
	warcFileReader, err := warc.NewReader(file, o.Offset, o.Force, o.SequentialGzip, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create warc file reader: %w", errors.Join(err, file.Close()))
	}
	defer func() { resultErr = errors.Join(resultErr, warcFileReader.Close()) }()

	var writer warcwriterconfig.Writer

	result := &conversion.Result{Result: stat.NewResult(path)}

	recovery := conversion.Recovery{Format: "WARC", Policy: o.Tail, Builder: o.BuilderOptions, PreserveVersion: o.PreserveVersion, DeferFallback: p.DeferFallback}
	if !o.SequentialGzip {
		recovery.AlignedWARC = file
	}
	raw := recovery.Records(ctx, warcFileReader.Records(), path, result)
	records := warc.Compose(raw, nil, o.RecordNum, o.RecordCount)
	for record, err := range records {
		if ctx.Err() != nil {
			return result, errors.Join(err, ctx.Err(), record.Close())
		}
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}

		if p.BeforeRecord != nil {
			p.BeforeRecord(record)
		}
		if writer == nil || !o.WarcWriterConfig.OneToOneWriter {
			warcDate, err := record.WarcRecord.WarcHeader().GetTime(gowarc.WarcDate)
			if err != nil {
				if p.MissingDate == nil {
					return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
				}
				// Use the configured date for naming only. Keep the original header.
				warcDate = *p.MissingDate
			}
			writer, err = getWriter(path, warcDate)
			if err != nil {
				return result, errors.Join(warc.ErrorFrom(record, err), record.Close())
			}
		}
		err = p.Handle(writer, record, result, result.Tail == conversion.Salvage)
		if err != nil {
			return result, warc.ErrorFrom(record, err)
		}
	}
	return result, nil
}

func (o *Options) CheckVersion(warcRecord gowarc.WarcRecord) error {
	if o.PreserveVersion && warcRecord.Version() != gowarc.V1_0 && warcRecord.Version() != gowarc.V1_1 {
		return fmt.Errorf("cannot preserve unsupported WARC version %v", warcRecord.Version())
	}
	return nil
}

type Builder func(gowarc.WarcRecord, []gowarc.WarcRecordOption) gowarc.WarcRecordBuilder

// Rebuild copies the original block into a builder with the requested header policy.
func (o *Options) Rebuild(warcRecord gowarc.WarcRecord, raw bool, builder Builder) (gowarc.WarcRecord, []error, error) {
	ioReader, err := warcRecord.Block().RawBytes()
	if err != nil {
		return nil, nil, err
	}
	opts := o.BuilderOptions
	if o.PreserveVersion {
		opts = append(slices.Clip(opts), gowarc.WithVersion(warcRecord.Version()))
	}
	if raw {
		opts = append(slices.Clip(opts), gowarc.WithSkipParseBlock(), gowarc.WithAddMissingDigest(false))
	}
	b := builder(warcRecord, opts)
	if _, err := b.ReadFrom(ioReader); err != nil {
		return nil, nil, errors.Join(err, b.Close())
	}
	return b.Build()
}
