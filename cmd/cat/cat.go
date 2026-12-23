// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cat

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/filter"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/warc"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	ShowWarcHeader      = "header"
	ShowWarcHeaderShort = "w"
	ShowWarcHeaderHelp  = "show WARC header"

	ShowProtocolHeader      = "protocol-header"
	ShowProtocolHeaderShort = "p"
	ShowProtocolHeaderHelp  = "show protocol header"

	ShowPayload      = "payload"
	ShowPayloadShort = "P"
	ShowPayloadHelp  = "show payload"

	Compression      = "compress"
	CompressionShort = "z"
	CompressionHelp  = "compress output (per record)"
)

type CatOptions struct {
	paths             []string
	offset            int64
	recordNum         int
	recordCount       int
	force             bool
	sequentialGzip    bool
	compress          bool
	continueOnError   bool
	filter            *filter.RecordFilter
	writer            *writer
	fileWalker        *filewalker.FileWalker
	warcRecordOptions []gowarc.WarcRecordOption
}

// Close releases the resources owned by the options. Call it after Run returns.
// Repeated calls are safe; Close must not run concurrently with Run or itself.
func (o *CatOptions) Close() error {
	var err error
	if o.fileWalker != nil {
		err = errors.Join(err, o.fileWalker.Close())
		o.fileWalker = nil
	}
	return err
}

type CatFlags struct {
	FileWalkerFlags       flag.FileWalkerFlags
	FilterFlags           flag.FilterFlags
	WarcIteratorFlags     flag.WarcIteratorFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	ErrorFlags            flag.ErrorFlags
}

func (f CatFlags) AddFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	f.FileWalkerFlags.AddFlags(cmd)
	f.FilterFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddSequentialGzip(cmd)
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)

	flags.BoolP(ShowWarcHeader, ShowWarcHeaderShort, false, ShowWarcHeaderHelp)
	flags.BoolP(ShowProtocolHeader, ShowProtocolHeaderShort, false, ShowProtocolHeaderHelp)
	flags.BoolP(ShowPayload, ShowPayloadShort, false, ShowPayloadHelp)
	flags.BoolP(Compression, CompressionShort, false, CompressionHelp)
}

func (f CatFlags) ShowWarcHeader() bool {
	return viper.GetBool(ShowWarcHeader)
}

func (f CatFlags) ShowProtocolHeader() bool {
	return viper.GetBool(ShowProtocolHeader)
}

func (f CatFlags) ShowPayload() bool {
	return viper.GetBool(ShowPayload)
}

func (f CatFlags) Compress() bool {
	return viper.GetBool("compress")
}

func (f CatFlags) ToOptions() (*CatOptions, error) {
	filter, err := f.FilterFlags.ToFilter()
	if err != nil {
		return nil, err
	}

	fileList, err := flag.ReadSrcFileList(f.FileWalkerFlags.SrcFileListFlags.SrcFileList())
	if err != nil {
		return nil, fmt.Errorf("failed to read from source file: %w", err)
	}

	writer := &writer{
		showWarcHeader:     f.ShowWarcHeader(),
		showProtocolHeader: f.ShowProtocolHeader(),
		showPayload:        f.ShowPayload(),
	}

	o := &CatOptions{
		paths:             fileList,
		offset:            f.WarcIteratorFlags.Offset(),
		recordCount:       f.WarcIteratorFlags.Limit(),
		recordNum:         f.WarcIteratorFlags.RecordNum(),
		force:             f.WarcIteratorFlags.Force(),
		sequentialGzip:    f.WarcIteratorFlags.SequentialGzip(),
		filter:            filter,
		continueOnError:   f.ErrorFlags.ContinueOnError(),
		compress:          f.Compress(),
		writer:            writer,
		warcRecordOptions: f.WarcRecordOptionFlags.FullReadOptions(),
	}

	o.fileWalker, err = f.FileWalkerFlags.ToFileWalker()
	if err != nil {
		return nil, fmt.Errorf("failed to create file walker: %w", err)
	}

	return o, nil
}

func NewCmdCat() *cobra.Command {
	flags := CatFlags{}

	cmd := &cobra.Command{
		Use:   "cat FILE/DIR ...",
		Short: "Concatenate and print warc files",
		Long:  ``,
		Example: `
# Print all content from a WARC file (in principle the same as zcat)
warc cat file1.warc.gz

# Pipe the payload of the 4th record into the image viewer feh
warc cat -n4 -P file1.warc.gz | feh -`,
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
	}

	flags.AddFlags(cmd)

	return cmd
}

func (o *CatOptions) Complete(cmd *cobra.Command, args []string) error {
	o.paths = append(o.paths, args...)

	// If no output is specified, show everything.
	// This way we can specify a single flag to show just that part of the record.
	if !o.writer.showWarcHeader && !o.writer.showProtocolHeader && !o.writer.showPayload {
		o.writer.showWarcHeader = true
		o.writer.showProtocolHeader = true
		o.writer.showPayload = true
	}

	return nil
}

// Validate validates the options
func (o *CatOptions) Validate() error {
	if len(o.paths) == 0 {
		return errors.New("missing file or directory")
	}
	return nil
}

// Run runs the cat command
// The caller must close the options after Run returns.
func (o *CatOptions) Run(ctx context.Context) error {
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	return o.fileWalker.ProcessInputs(ctx, o.paths, 0, o.continueOnError, o.handleFile)
}

// handleFile reads a WARC file and writes the content to stdout
func (o *CatOptions) handleFile(ctx context.Context, fs afero.Fs, path string) (resultErr error) {
	f, err := fs.Open(path)
	if err != nil {
		return err
	}
	warcFileReader, err := warc.NewReader(f, o.offset, o.force, o.sequentialGzip, o.warcRecordOptions...)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	defer func() {
		resultErr = errors.Join(resultErr, warcFileReader.Close())
	}()

	raw := warc.ProcessRecords(ctx, warcFileReader.Records(), warc.LogRecovery(path), nil)

	records := warc.Compose(raw, o.filter, o.recordNum, o.recordCount)
	var stream *gowarc.Writer
	if o.compress && o.writer.complete() {
		stream, err = gowarc.NewWriter(os.Stdout, gowarc.WriterConfig{Compression: gowarc.Gzip})
		if err != nil {
			return err
		}
		defer func() {
			if err := stream.Close(); err != nil && !errors.Is(resultErr, err) {
				resultErr = errors.Join(resultErr, err)
			}
		}()
	}
	for record, err := range records {
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err(), record.Close())
		}
		if err != nil {
			return warc.ErrorFrom(record, err)
		}
		if stream != nil {
			_, err = stream.Write(record.WarcRecord)
		} else {
			err = o.handleRecord(os.Stdout, record)
		}
		if err = errors.Join(err, record.Close()); err != nil {
			return warc.ErrorFrom(record, err)
		}
	}
	return nil
}

func (o *CatOptions) handleRecord(w io.Writer, record gowarc.Record) (resultErr error) {
	if o.writer.showProtocolHeader != o.writer.showPayload && (warc.RawFallback(record.Validation) || warc.UnparsedHTTP(record.WarcRecord)) {
		return errors.New("cannot extract protocol headers or decoded payload from an unparsed block")
	}
	if o.compress {
		gw := gzip.NewWriter(w)
		defer func() { resultErr = errors.Join(resultErr, gw.Close()) }()
		w = gw
	}
	return o.writer.writeWarcRecord(w, record.WarcRecord)
}

type writer struct {
	showWarcHeader     bool
	showProtocolHeader bool
	showPayload        bool
}

const CRLF = "\r\n"

func (c *writer) complete() bool {
	return c.showWarcHeader && c.showProtocolHeader && c.showPayload
}

func (c *writer) writeWarcRecord(w io.Writer, warcRecord gowarc.WarcRecord) error {
	if c.complete() {
		_, err := gowarc.WriteRecord(w, warcRecord)
		return err
	}
	if c.showProtocolHeader && !c.showPayload {
		if _, ok := warcRecord.Block().(gowarc.ProtocolHeaderBlock); !ok {
			return errors.New("record has no protocol header")
		}
	}
	if c.showWarcHeader {
		// Write WARC record version
		_, err := fmt.Fprintf(w, "%v%s", warcRecord.Version(), CRLF)
		if err != nil {
			return fmt.Errorf("failed to write WARC record version: %w", err)
		}

		// Write WARC header
		_, err = warcRecord.WarcHeader().Write(w)
		if err != nil {
			return fmt.Errorf("failed to write WARC header: %w", err)
		}

		// Write newline
		_, err = w.Write([]byte(CRLF))
		if err != nil {
			return fmt.Errorf("failed to write separator: %w", err)
		}
	}

	if c.showProtocolHeader && !c.showPayload {
		if headerBlock, ok := warcRecord.Block().(gowarc.ProtocolHeaderBlock); ok {
			_, err := w.Write(headerBlock.ProtocolHeaderBytes())
			if err != nil {
				return fmt.Errorf("failed to write protocol header: %w", err)
			}
		}
	}

	if c.showPayload {
		if payloadBlock, ok := warcRecord.Block().(gowarc.PayloadBlock); ok && !c.showProtocolHeader {
			reader, err := payloadBlock.PayloadBytes()
			if err != nil {
				return fmt.Errorf("failed to read payload: %w", err)
			}
			_, err = io.Copy(w, reader)
			if err != nil {
				return fmt.Errorf("failed to write payload: %w", err)
			}
		} else {
			reader, err := warcRecord.Block().RawBytes()
			if err != nil {
				return fmt.Errorf("failed to write raw bytes of record block: %w", err)
			}
			_, err = io.Copy(w, reader)
			if err != nil {
				return fmt.Errorf("failed to write raw bytes of record block: %w", err)
			}
		}
	}

	// Write end of record separator
	_, err := w.Write([]byte(CRLF + CRLF))
	if err != nil {
		return fmt.Errorf("failed to write end of record separator: %w", err)
	}

	return nil
}
