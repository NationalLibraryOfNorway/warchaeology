// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"fmt"

	"github.com/nationallibraryofnorway/gowarc/v3"
	"github.com/nationallibraryofnorway/warchaeology/v5/cmd/internal/flag"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type IndexFlags struct {
	CaptureDatabaseFlags  flag.CaptureDatabaseFlags
	FileWalkerFlags       flag.FileWalkerFlags
	FilterFlags           flag.FilterFlags
	WarcIteratorFlags     flag.WarcIteratorFlags
	WarcRecordOptionFlags flag.WarcRecordOptionFlags
	ErrorFlags            flag.ErrorFlags
	ConcurrencyFlags      flag.ConcurrencyFlags
	InputHookFlags        *flag.InputHookFlags
}

func NewIndexFlags() IndexFlags { return IndexFlags{InputHookFlags: &flag.InputHookFlags{}} }

func (f IndexFlags) AddFlags(cmd *cobra.Command) {
	f.FileWalkerFlags.AddFlags(cmd, flag.WithDefaultSuffixes([]string{".warc", ".warc.gz", ".wacz"}))
	f.FilterFlags.AddFlags(cmd)
	f.WarcIteratorFlags.AddFlags(cmd)
	f.WarcRecordOptionFlags.AddFlags(cmd)
	f.ErrorFlags.AddFlags(cmd)
	f.ConcurrencyFlags.AddFlags(cmd)
	f.InputHookFlags.AddFlags(cmd)
	f.CaptureDatabaseFlags.AddFlags(cmd)
	cmd.Flags().Bool("fulltext", false, "index available text extracts in embedded Bleve")
	cmd.Flags().Bool("fulltext-rebuild", false, "rebuild text search from registered captures")
	cmd.Flags().String("fulltext-dir", "", "Bleve index directory (default: fulltext subdirectory of the index database)")
	cmd.Flags().String("long-url-keys", "preserve", "persistent Badger ingestion of URL keys over 60000 bytes: preserve, skip, or error; file exports always preserve keys")
	cmd.Flags().String("wacz-index", "auto", "WACZ indexing: auto imports embedded indexes; warc indexes contained WARCs")
	cmd.Flags().String("index-format", "cdxj", "cdxj, cdx11, cdx14, cdxpb or badger")
	cmd.Flags().String(flag.IndexFile, "-", "index export filename or - for stdout")
	cmd.Flags().String("index-tmp-dir", "", "temporary sort directory")
	cmd.Flags().Bool("sort", false, "sort and deduplicate text index output on stdout")
	cmd.Flags().String("dir-root", "", "export filenames relative to this directory")
	cmd.Flags().Bool("post-append", false, "include paired request method and body in capture keys")
}

func (f IndexFlags) ToOptions() (*IndexOptions, error) {
	parser := f.WarcRecordOptionFlags
	o := &IndexOptions{
		WarnValidation: parser.LenientValidation(),
		LongURLKeys:    viper.GetString("long-url-keys"),
		WaczIndex:      viper.GetString("wacz-index"),
		WaczConfig: fmt.Sprintf("strict=%t;lenient=%t;lax-host-parsing=%t",
			parser.StrictValidation(), parser.LenientValidation(), parser.LaxHostParsing()),
		Fulltext:          viper.GetBool("fulltext"),
		TextRebuild:       viper.GetBool("fulltext-rebuild"),
		TextDir:           viper.GetString("fulltext-dir"),
		Concurrency:       f.ConcurrencyFlags.Concurrency(),
		Force:             f.WarcIteratorFlags.Force(),
		ContinueOnError:   f.ErrorFlags.ContinueOnError(),
		WarcRecordOptions: parser.IndexRecordOptions(),
		PostAppend:        viper.GetBool("post-append"),
		DirRoot:           viper.GetString("dir-root"),
		Offset:            f.WarcIteratorFlags.Offset(),
		Nth:               f.WarcIteratorFlags.RecordNum(),
		Limit:             f.WarcIteratorFlags.Limit(),
	}
	var e error
	o.format = viper.GetString("index-format")
	if o.format == badgerFormat {
		o.database, e = f.CaptureDatabaseFlags.ToOptions()
		if e != nil {
			return nil, e
		}
	}
	o.output = viper.GetString(flag.IndexFile)
	o.tmpDir = viper.GetString("index-tmp-dir")
	o.sort = viper.GetBool("sort")
	o.Paths, e = flag.ReadSrcFileList(f.FileWalkerFlags.SrcFileListFlags.SrcFileList())
	if e != nil {
		return nil, e
	}
	o.Filter, e = f.FilterFlags.ToFilter()
	if e != nil {
		return nil, e
	}
	if len(f.FilterFlags.RecordType()) == 0 {
		o.Filter.RecordTypes = gowarc.Response | gowarc.Revisit | gowarc.Resource | gowarc.Metadata
		o.DefaultRecords = true
	}
	o.OpenInputFileHook, e = f.InputHookFlags.ToOpenInputFileHook()
	if e != nil {
		return nil, e
	}
	o.CloseInputFileHook, e = f.InputHookFlags.ToCloseInputFileHook()
	if e != nil {
		return nil, e
	}
	o.FileWalker, e = f.FileWalkerFlags.ToFileWalker()
	if e != nil {
		return nil, fmt.Errorf("file walker: %w", e)
	}
	return o, nil
}
