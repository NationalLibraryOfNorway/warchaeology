// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"context"
	"errors"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/warccommand"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/conversion"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
)

type ConvertWarcFlags warccommand.Flags

func NewConvertWarcFlags() ConvertWarcFlags {
	return ConvertWarcFlags(warccommand.NewFlags())
}

func (f ConvertWarcFlags) AddFlags(cmd *cobra.Command) {
	warccommand.Flags(f).AddFlags(cmd)
}

// ConvertWarcOptions retains the public fields used by callers constructing options directly.
type ConvertWarcOptions warccommand.Options

func (o *ConvertWarcOptions) fileOptions() *warccommand.Options {
	return (*warccommand.Options)(o)
}

func (o *ConvertWarcOptions) Close() error {
	return o.fileOptions().Close()
}

func (o *ConvertWarcOptions) Complete(cmd *cobra.Command, args []string) error {
	return o.fileOptions().Complete(cmd, args)
}

func (o *ConvertWarcOptions) Validate() error {
	return o.fileOptions().Validate()
}

func (f ConvertWarcFlags) ToConvertWarcOptions(cmd *cobra.Command) (*ConvertWarcOptions, error) {
	tail, err := flag.TailFromFlags()
	if err != nil {
		return nil, err
	}
	o, err := warccommand.Flags(f).Options(tail)
	if err != nil {
		return nil, err
	}
	o.ReadProfile = o.Profile(f.WarcRecordOptionFlags.PreservationProfile(), "repair=false") + ";version=" + f.WarcWriterConfigFlags.WarcVersion()
	return (*ConvertWarcOptions)(o), nil
}

func NewCmdConvertWarc() *cobra.Command {
	flags := NewConvertWarcFlags()
	cmd := &cobra.Command{
		Use:   "warc FILE/DIR ...",
		Short: "Rewrite WARCs with different output settings",
		Long: `Rewrite WARC files with the selected output settings, including compression.
Preserve each source record's WARC version by default, including mixed
1.0 and 1.1 inputs. Generated records without a source use 1.1 in preserve
mode. Use --warc-version=1.1 or --warc-version=1.0 to force a version.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := flags.ToConvertWarcOptions(cmd)
			if err != nil {
				return err
			}
			return o.fileOptions().Execute(cmd, args, o.Run)
		},
		ValidArgsFunction: flag.SuffixCompletionFn,
	}

	flags.AddFlags(cmd)
	return cmd
}

func (o *ConvertWarcOptions) Run(ctx context.Context) error {
	runner := o.fileOptions().Runner()
	return runner.Run(ctx, o.Paths, o.handleFile)
}

func (o *ConvertWarcOptions) handleFile(ctx context.Context, fs afero.Fs, path string, getWriter conversion.GetWriter) (stat.Result, error) {
	return o.fileOptions().Input().ProcessFile(ctx, fs, path, getWriter, conversion.WARCProcessor{Handle: o.handleRecord})
}

func (o *ConvertWarcOptions) handleRecord(warcFileWriter warcwriterconfig.Writer, record gowarc.Record, result stat.Result, salvaged bool) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, record.Close()) }()

	warcRecord := record.WarcRecord
	rebuild := o.fileOptions().RebuildOptions()
	if err := rebuild.CheckVersion(warcRecord); err != nil {
		return err
	}
	warc.ReportValidation(record, func(issue error) { o.Policy.Report(record, result, issue) })
	raw := warc.RawFallback(record.Validation) || warc.UnparsedHTTP(warcRecord)
	if salvaged || o.PreserveVersion || raw && warcRecord.Version() == o.WarcWriterConfig.WarcVersion {
		return conversion.WriteRecord(warcFileWriter, warcRecord, result)
	}
	rebuilt, _, err := rebuild.Rebuild(warcRecord, raw, conversionBuilder)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, rebuilt.Close()) }()
	return conversion.WriteRecord(warcFileWriter, rebuilt, result)
}

func conversionBuilder(src gowarc.WarcRecord, opts []gowarc.WarcRecordOption) gowarc.WarcRecordBuilder {
	if src.Type() == 0 {
		return gowarc.NewRecordBuilderFromHeader(src.WarcHeader(), opts...)
	}
	b := gowarc.NewRecordBuilder(src.Type(), opts...)
	for _, field := range *src.WarcHeader() {
		if field.Name != gowarc.WarcType {
			b.AddWarcHeader(field.Name, field.Value)
		}
	}
	return b
}
