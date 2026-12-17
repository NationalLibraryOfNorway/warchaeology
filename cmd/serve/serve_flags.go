// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package serve

import (
	"strings"
	"time"

	indexcmd "github.com/nationallibraryofnorway/warchaeology/v5/cmd/index"
	"github.com/nationallibraryofnorway/warchaeology/v5/cmd/internal/flag"
	cdx "github.com/nationallibraryofnorway/warchaeology/v5/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/server/captures"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type ServeFlags struct{ IndexFlags indexcmd.IndexFlags }

func NewServeFlags() ServeFlags { return ServeFlags{IndexFlags: indexcmd.NewIndexFlags()} }

func (f ServeFlags) AddFlags(cmd *cobra.Command) {
	f.IndexFlags.AddFlags(cmd)
	cmd.Flags().Lookup(flag.IndexFile).Hidden = true
	cmd.Flags().Lookup("wacz-index").Usage = "WACZ indexing: auto imports embedded indexes; warc scans contained WARCs; direct serves one embedded index read-only"
	_ = cmd.Flags().Set("index-format", badgerFormat)
	cmd.Flags().Lookup("index-format").DefValue = badgerFormat
	cmd.Flags().Lookup("index-format").Usage = "badger or zipnum"
	cmd.Flags().Lookup("index-format").Changed = false
	flags := cmd.Flags()
	flags.String("warc-root", "", "serve referenced WARC files beneath this directory with a standalone capture index")
	flags.String("collections-dir", "", "directory of independently writable collections")
	flags.Int64("upload-max-bytes", 128<<20, "maximum decoded CDX upload bytes")
	flags.Int("upload-max-line", 1<<20, "maximum bytes per uploaded index row")
	flags.Duration("upload-timeout", 5*time.Minute, "maximum upload duration")
	flags.Bool("skip-overflow-scans", false, "use only inline Badger rows for prefix, host and domain CDX queries")
	flags.Int("query-scan-limit", 10000, "maximum captures examined by interactive queries")
	flags.Int("query-result-limit", 10000, "maximum returned interactive captures")
	flags.String("address", ":9999", "HTTP listen address")
	flags.String("playback-url-base", "", "playback collection URL for console replay links (e.g. https://replay.example.org/archive/)")
	flags.String("path-prefix", "", "prefix for all routes")
	flags.Bool("read-only", false, "reject ingestion and report mutations")
	flags.Bool("allow-same-origin-replay", false, "enable raw archived HTTP responses on the management origin")
	flags.String("zipnum-dir", "", "immutable published zipnum cluster")
	flags.Int("warcserver-prefix-max-records", 1000, "warcserver prefix result limit")
}

func (f ServeFlags) ToOptions(args ...string) (*ServeOptions, error) {
	o := &ServeOptions{
		warcRoot:        viper.GetString("warc-root"),
		address:         viper.GetString("address"),
		fulltext:        viper.GetBool("fulltext"),
		playbackURLBase: viper.GetString("playback-url-base"),
		textDir:         viper.GetString("fulltext-dir"),
		textRebuild:     viper.GetBool("fulltext-rebuild"),
		collectionsDir:  viper.GetString("collections-dir"),
		httpOptions: captures.Options{
			SkipOverflowScans: viper.GetBool("skip-overflow-scans"),
			MaxBytes:          viper.GetInt64("upload-max-bytes"),
			MaxLine:           viper.GetInt("upload-max-line"),
			TempDir:           viper.GetString("index-tmp-dir"),
			UploadTimeout:     viper.GetDuration("upload-timeout"),
			ScanLimit:         viper.GetInt("query-scan-limit"),
			ResultLimit:       viper.GetInt("query-result-limit"),
		},
		prefix:                strings.TrimRight(viper.GetString("path-prefix"), "/"),
		format:                viper.GetString("index-format"),
		zipnumDir:             viper.GetString("zipnum-dir"),
		readOnly:              viper.GetBool("read-only"),
		allowSameOriginReplay: viper.GetBool("allow-same-origin-replay"),
		hasInputs:             viper.GetString("source-file-list") != "",
		prefixLimit:           viper.GetInt("warcserver-prefix-max-records"),
		waczMode:              viper.GetString("wacz-index"),
	}
	if len(args) == 1 && cdx.IsIndexFile(args[0]) {
		o.flatPath = args[0]
		o.mode = standaloneMode
	} else if o.waczMode == directWacz {
		o.mode = directWACZMode
	} else if o.collectionsDir != "" {
		o.mode = collectionsMode
	} else if o.format == zipnumFormat {
		o.mode = zipnumMode
	}
	if o.mode != nativeMode {
		return o, nil
	}
	var err error
	o.database, err = f.IndexFlags.CaptureDatabaseFlags.ToOptions()
	if err != nil {
		return nil, err
	}
	o.database.ReadOnly = o.readOnly
	if !o.readOnly {
		o.ingestion, err = f.IndexFlags.ToOptions()
		if err != nil {
			return nil, err
		}
	}
	return o, nil
}
