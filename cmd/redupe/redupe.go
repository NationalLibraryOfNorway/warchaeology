// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

// Package redupe rebuilds time-partitioned WARC collections without discarding captures.
package redupe

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/badgeropts"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/publication"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/warcwriterconfig"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	minimumSizeGainFlag = "min-size-gain"
	intervalFlag        = "interval"
	anchorFlag          = "anchor"
	auditFlag           = "audit"
	reportFlag          = "report"
	indexDirFlag        = "index-dir"
	verifyPayloadsFlag  = "verify-payloads"
	manifestFlag        = "manifest"
)

type RedupeFlags struct {
	FileWalkerFlags  flag.FileWalkerFlags
	InputHookFlags   flag.InputHookFlags
	OutputHookFlags  flag.OutputHookFlags
	WriterFlags      flag.WarcWriterConfigFlags
	ConcurrencyFlags flag.ConcurrencyFlags
}

func NewRedupeFlags() *RedupeFlags { return &RedupeFlags{} }

func (f *RedupeFlags) AddFlags(cmd *cobra.Command) {
	f.FileWalkerFlags.AddFlags(cmd)
	f.InputHookFlags.AddFlags(cmd)
	f.OutputHookFlags.AddFlags(cmd)
	f.WriterFlags.AddFlags(cmd)
	cmd.Flags().Lookup(flag.OneToOne).Usage = "keep each input basename in each UTC period (one file per input per period)"
	cmd.Flags().Lookup(flag.NameGenerator).Usage = "output naming strategy (default or identity, equivalent to --one-to-one)"
	cmd.Flags().IntP(flag.Concurrency, "c", 1, flag.ConcurrencyHelp)
	cmd.Flags().String(intervalFlag, "year", "ISO 8601 period (PnYnMnDTnHnMnS or PnW) or year, month, day")
	cmd.Flags().String(anchorFlag, "", "UTC boundary (YYYY-MM-DD or YYYY-MM-DDThh:mm:ss, defaults to 1970-01-01)")
	cmd.Flags().Bool(auditFlag, false, "plan without writing replacement WARCs")
	cmd.Flags().Bool(verifyPayloadsFlag, false, "verify preview payloads or fully verify staged output")
	cmd.Flags().Bool(manifestFlag, false, "write a source-to-output manifest for each published period")
	cmd.Flags().String(reportFlag, "", "write the audit or transformation report as JSON")
	cmd.Flags().String(indexDirFlag, "", "local working directory; retained run state enables safe restart")
	cmd.Flags().String(minimumSizeGainFlag, "2KB", "minimum payload size saving required to emit a revisit")
}

type RedupeOptions struct {
	Interval, Anchor                string
	span                            interval
	anchorDate                      time.Time
	reportWriter                    io.Writer
	Paths                           []string
	Audit, VerifyPayloads, Manifest bool
	ReportPath, IndexDir, OutputDir string
	Concurrency                     int
	MinimumSizeGain                 bytesize.Size
	FileWalker                      *filewalker.FileWalker
	OpenInputFileHook               hooks.OpenInputFileHook
	CloseInputFileHook              hooks.CloseInputFileHook
	WriterConfig                    *warcwriterconfig.WarcWriterConfig
	previewWriter                   *warcwriterconfig.WarcWriterOptions
	inventory                       *inventory.ReferenceIndex
	findings                        *os.File
	state                           *badger.DB
	sources                         []sourceSnapshot
	workDir                         string
	temporaryIndex                  bool
	report                          Report
}

func (f *RedupeFlags) ToRedupeOptions() (_ *RedupeOptions, err error) {
	minimumGain, err := flag.SizeValue(minimumSizeGainFlag)
	if err != nil {
		return nil, err
	}
	writer, err := f.WriterFlags.WriterOptions()
	if err != nil {
		return nil, err
	}

	o := &RedupeOptions{
		Interval:        viper.GetString(intervalFlag),
		Anchor:          viper.GetString(anchorFlag),
		Audit:           viper.GetBool(auditFlag),
		VerifyPayloads:  viper.GetBool(verifyPayloadsFlag),
		ReportPath:      viper.GetString(reportFlag),
		IndexDir:        viper.GetString(indexDirFlag),
		OutputDir:       f.WriterFlags.OutputDir(),
		Concurrency:     f.ConcurrencyFlags.Concurrency(),
		MinimumSizeGain: minimumGain,
		previewWriter:   writer,
		Manifest:        viper.GetBool(manifestFlag),
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	if err := o.validateInterval(); err != nil {
		return nil, err
	}
	if (writer.WarcFileNameGenerator != "default" && writer.WarcFileNameGenerator != "identity") || writer.SubDirPattern != "" {
		return nil, errors.New("redupe uses UTC period directories with default or identity filenames")
	}
	if writer.OneToOneWriter || writer.WarcFileNameGenerator == "identity" {
		if strings.ContainsAny(writer.FilePrefix, `/\`) {
			return nil, errors.New("identity filename prefix cannot contain path separators")
		}
		writer.OneToOneWriter = true
		writer.ConcurrentWriters = 1
		writer.MaxFileSize = 0
	}
	o.Paths, err = flag.ReadSrcFileList(f.FileWalkerFlags.SrcFileListFlags.SrcFileList())
	if err != nil {
		return nil, err
	}
	o.FileWalker, err = f.FileWalkerFlags.ToFileWalker()
	if err != nil {
		return nil, err
	}
	o.OpenInputFileHook, err = f.InputHookFlags.ToOpenInputFileHook()
	if err != nil {
		return nil, err
	}
	o.CloseInputFileHook, err = f.InputHookFlags.ToCloseInputFileHook()
	if err != nil {
		return nil, err
	}
	if !o.Audit {
		if err = os.MkdirAll(o.OutputDir, 0755); err != nil {
			return nil, err
		}
		o.WriterConfig, err = writer.Build("redupe")
		if err != nil {
			return nil, err
		}
	}
	return o, nil
}

func NewCmdRedupe() *cobra.Command {
	f := NewRedupeFlags()
	cmd := &cobra.Command{
		Use:   "redupe SOURCE...",
		Short: "Build deduplicated WARC collections by UTC time interval",
		Long: `Build a new WARC collection for each UTC period (default: calendar year).
Each record's WARC-Date determines its period. Directories use the period
start in UTC. Boundaries extend in both directions from --anchor.
Use whole numbers, for example P1Y6M or PT1H30M. Each boundary applies
calendar months first, clamping to the last day when needed, then adds
days and clock time. Date-only anchors use midnight UTC.
Weeks start on Thursday by default. Use --anchor 1970-01-05 for Mondays.

Redupe resolves existing revisits against the supplied source WARCs. Within
each period it stores the first eligible copy of a payload in full. Later
captures with the same payload can refer to that copy when the space savings
meet --min-size-gain. For example, if January's first capture refers to a body
stored in December, redupe writes the body into January's collection. January
can then be replayed independently. Include the source WARCs that hold those
referenced payloads, even when they come from an earlier period.

Use --one-to-one to retain each input basename within each period. A file
spanning multiple periods produces one WARC in each affected directory.

Files are processed in path order by default. With --concurrency greater
than one, donor selection can vary. Redupe retries forward references after
scanning the inputs. Unresolved revisits prevent publication of their periods.

Use --audit for a reference and dependency preview. Add --verify-payloads for
verified rewrite counts or full staged payload verification. Use --manifest
to record source-to-output mappings.`,
		Example:           "  warc redupe --recursive --interval month --output-dir monthly/ sources/\n  warc redupe --interval P3M --anchor 2020-02-01 --output-dir quarters/ sources/",
		ValidArgsFunction: flag.SuffixCompletionFn,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			o, err := f.ToRedupeOptions()
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, o.Close()) }()
			if err = o.Complete(cmd, args); err != nil {
				return err
			}
			if err = o.Validate(); err != nil {
				return err
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer cancel()
			cmd.SilenceUsage = true
			return o.Run(ctx)
		},
	}
	f.AddFlags(cmd)
	return cmd
}

func (o *RedupeOptions) Complete(cmd *cobra.Command, args []string) error {
	o.reportWriter = cmd.OutOrStdout()
	o.Paths = append(o.Paths, args...)
	return nil
}

func (o *RedupeOptions) checkReportPaths(ctx context.Context) error {
	if o.ReportPath != "" && o.IndexDir != "" {
		root, err := resolvedPath(o.IndexDir)
		if err != nil {
			return err
		}
		dest, err := resolvedPath(o.ReportPath)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, dest)
		if err == nil {
			first, _, _ := strings.Cut(rel, string(filepath.Separator))
			if first == "run-state" || strings.HasPrefix(first, "inventory-") || rel == "findings.jsonl" {
				return errors.New("report overlaps managed working files")
			}
		}
	}
	if o.OutputDir != "" {
		root, err := resolvedPath(o.OutputDir)
		if err != nil {
			return err
		}
		paths := []string{o.IndexDir}
		if o.ReportPath != "" {
			paths = append(paths, o.ReportPath, o.ReportPath+".findings.jsonl")
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			resolved, err := resolvedPath(p)
			if err != nil {
				return err
			}
			abs, err := filepath.Abs(p)
			if err != nil {
				return err
			}
			parent, err := resolvedPath(filepath.Dir(abs))
			if err != nil {
				return err
			}
			for _, dest := range []string{resolved, filepath.Join(parent, filepath.Base(abs))} {
				if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(dest)) {
					continue
				}
				rel, err := filepath.Rel(root, dest)
				if err != nil {
					return err
				}
				first, _, _ := strings.Cut(rel, string(filepath.Separator))
				if managedPeriod(first) {
					return fmt.Errorf("destination inside managed period: %s", p)
				}
			}
		}
	}
	if o.ReportPath != "" {
		return o.FileWalker.CheckOutputPaths(ctx, o.Paths, o.ReportPath, o.ReportPath+".findings.jsonl")
	}
	if o.IndexDir != "" {
		return o.FileWalker.CheckOutputPaths(ctx, o.Paths, filepath.Join(o.IndexDir, "findings.jsonl"))
	}
	return nil
}

func (o *RedupeOptions) Validate() error {
	if err := o.validateInterval(); err != nil {
		return err
	}
	if len(o.Paths) == 0 {
		return errors.New("missing source files or directories")
	}
	if o.FileWalker == nil || o.FileWalker.Fs == nil {
		return errors.New("missing input filesystem")
	}
	if !o.Audit && o.FileWalker.Fs.Name() == "OsFs" {
		output, err := resolvedPath(o.OutputDir)
		if err != nil {
			return err
		}
		for _, path := range o.Paths {
			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				continue
			}
			source, err := resolvedPath(path)
			if err != nil {
				return err
			}
			if !strings.EqualFold(filepath.VolumeName(source), filepath.VolumeName(output)) {
				continue
			}
			rel, err := filepath.Rel(source, output)
			if err != nil {
				return err
			}
			if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return errors.New("output directory must be outside source directories")
			}
		}
	}

	if o.Concurrency < 1 {
		return errors.New("concurrency must be positive")
	}
	if o.MinimumSizeGain < 0 {
		return errors.New("min-size-gain must be nonnegative")
	}
	if !o.Audit && o.WriterConfig == nil {
		return errors.New("missing writer configuration")
	}
	return nil
}

func (o *RedupeOptions) Close() error {
	var err error
	if o.findings != nil {
		err = errors.Join(err, o.findings.Sync(), o.findings.Close())
		o.findings = nil
	}
	if o.inventory != nil {
		err = errors.Join(err, o.inventory.Close())
		o.inventory = nil
	}
	if o.workDir != "" {
		if e := os.RemoveAll(o.workDir); e != nil {
			err = errors.Join(err, e)
		} else {
			err = errors.Join(err, o.clearInventory())
		}
		o.workDir = ""
	}
	if o.state != nil {
		err = errors.Join(err, o.state.Close())
		o.state = nil
	}
	if o.WriterConfig != nil {
		err = errors.Join(err, o.WriterConfig.Close())
		o.WriterConfig = nil
	}
	if o.FileWalker != nil {
		err = errors.Join(err, o.FileWalker.Close())
		o.FileWalker = nil
	}
	if o.temporaryIndex {
		err = errors.Join(err, os.RemoveAll(o.IndexDir))
		o.temporaryIndex = false
	}
	return err
}

func (o *RedupeOptions) clearInventory() error {
	return o.state.Update(func(tx *badger.Txn) error { return tx.Delete([]byte("!inventory")) })
}

func (o *RedupeOptions) open(ctx context.Context) (err error) {
	if o.IndexDir == "" {
		o.IndexDir, err = os.MkdirTemp("", "warc-redupe-*")
		o.temporaryIndex = err == nil
	} else {
		err = os.MkdirAll(o.IndexDir, 0755)
	}
	if err != nil {
		return err
	}
	// Keep a lock for the whole run, including inventory and publication.
	o.state, err = badger.Open(badgeropts.DefaultOptions(filepath.Join(o.IndexDir, "run-state")).WithLogger(nil).WithSyncWrites(true))
	if err != nil {
		return err
	}
	if err = o.state.Update(func(tx *badger.Txn) error {
		item, e := tx.Get([]byte("!format"))
		if e == nil {
			return item.Value(func(b []byte) error {
				if string(b) != "redupe-ledger-v5" {
					return errors.New("incompatible redupe ledger; use a new index directory")
				}
				return nil
			})
		}
		if e != badger.ErrKeyNotFound {
			return e
		}
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Rewind()
		if it.Valid() {
			return errors.New("legacy redupe ledger; use a new index directory")
		}
		return tx.Set([]byte("!format"), []byte("redupe-ledger-v5"))
	}); err != nil {
		return err
	}
	parent, err := filepath.Abs(o.IndexDir)
	if err != nil {
		return err
	}
	var stale string
	if err := o.getState("!inventory", &stale); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	if stale != "" {
		if filepath.Clean(stale) != stale || filepath.Dir(stale) != parent || !strings.HasPrefix(filepath.Base(stale), "inventory-") {
			return errors.New("invalid recorded inventory directory")
		}
		if err := os.RemoveAll(stale); err != nil {
			return err
		}
	}
	next := filepath.Join(parent, "inventory-"+rand.Text())
	if err := o.putState("!inventory", next); err != nil {
		return err
	}
	if err := os.Mkdir(next, 0700); err != nil {
		return errors.Join(err, o.clearInventory())
	}
	o.workDir = next
	o.inventory, err = inventory.OpenReferenceIndex(filepath.Join(o.workDir, "scratch"))
	if err != nil {
		return err
	}

	auditPath := o.ReportPath + ".findings.jsonl"
	if o.ReportPath == "" {
		auditPath = filepath.Join(o.IndexDir, "findings.jsonl")
	}
	if o.temporaryIndex && o.ReportPath == "" {
		o.findings, err = os.CreateTemp("", "warc-redupe-findings-*.jsonl")
		if err == nil {
			auditPath = o.findings.Name()
		}
	} else {
		o.findings, err = createFindings(auditPath)
	}
	if err == nil {
		o.report.FindingsArtifact = auditPath
	}
	return err
}

func (o *RedupeOptions) validateInterval() error {
	// Keep the original names in reports and restart fingerprints.
	switch o.Interval {
	case "", "P1Y":
		o.Interval = "year"
	case "P1M":
		o.Interval = "month"
	case "P1D":
		o.Interval = "day"
	}
	span, err := parseInterval(o.Interval)
	if err != nil {
		return err
	}
	const epoch = "1970-01-01"
	if o.Anchor == "" && o.Interval != "year" && o.Interval != "month" && o.Interval != "day" {
		o.Anchor = epoch
	}
	anchor, err := parseAnchor(cmp.Or(o.Anchor, epoch))
	if err != nil {
		return err
	}
	o.span, o.anchorDate = span, anchor
	return nil
}

func (o *RedupeOptions) period(date time.Time) string {
	start := o.span.start(date, o.anchorDate)
	if start.Year() < 0 || start.Year() > 9999 {
		return ""
	}
	return start.Format(o.span.layout(o.anchorDate))
}

func managedPeriod(name string) bool {
	if strings.HasPrefix(name, ".redupe-") {
		return true
	}
	for _, layout := range []string{"2006", "2006-01", time.DateOnly, periodTimeLayout} {
		if _, err := time.Parse(layout, name); len(name) == len(layout) && err == nil {
			return true
		}
	}
	return false
}

// Resolve existing ancestors of destinations that will be created by open.
func resolvedPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, e := os.Lstat(path); e == nil {
		return "", err
	}
	parent, err := resolvedPath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

// Replace the directory entry so a hard-linked old findings file is never truncated.
func createFindings(path string) (*os.File, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".findings-*")
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err == nil {
		err = publication.Rename(f.Name(), path, true)
	}
	if err != nil {
		return nil, errors.Join(err, os.Remove(f.Name()))
	}
	return os.OpenFile(path, os.O_WRONLY, 0600)
}
