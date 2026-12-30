// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warccommand

import (
	"context"
	"errors"
	"fmt"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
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
	flag.AddTailFlag(cmd)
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

func (o *Options) RebuildOptions() warc.RebuildOptions {
	return warc.RebuildOptions{PreserveVersion: o.PreserveVersion, BuilderOptions: o.BuilderOptions}
}

func (o *Options) Input() conversion.WARCInput {
	return conversion.WARCInput{
		Offset:         o.Offset,
		Force:          o.Force,
		SequentialGzip: o.SequentialGzip,
		RecordNum:      o.RecordNum,
		RecordCount:    o.RecordCount,
		ReaderOptions:  o.WarcRecordOptions,
		OneToOne:       o.WarcWriterConfig.OneToOneWriter,
		Tail:           o.Tail,
		Rebuild:        o.RebuildOptions(),
	}
}
