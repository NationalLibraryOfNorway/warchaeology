// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package repair

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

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

type RepairFlags struct{ warccommand.Flags }

func NewRepairFlags() RepairFlags {
	return RepairFlags{Flags: warccommand.NewFlags()}
}

type RepairOptions struct {
	warccommand.Options
	only          selection
	verifyOptions []gowarc.WarcRecordOption
}

func (f RepairFlags) AddFlags(cmd *cobra.Command) {
	f.Flags.AddFlags(cmd)
	addOnlyFlag(cmd)
}

func (f RepairFlags) ToRepairOptions(cmd *cobra.Command) (*RepairOptions, error) {
	only, err := readSelection(cmd)
	if err != nil {
		return nil, err
	}
	tail, err := flag.TailFromFlags()
	if err != nil {
		return nil, err
	}
	if len(only) > 0 && (tail != conversion.Reject || f.WarcWriterConfigFlags.WarcVersion() != "preserve") {
		return nil, errors.New("--only requires --warc-version preserve and --incomplete-tail reject")
	}
	shared, err := f.Options(tail)
	if err != nil {
		return nil, err
	}
	o := &RepairOptions{Options: *shared, only: only}
	o.ReadProfile = o.Profile(f.WarcRecordOptionFlags.PreservationProfile(), "repair=true")
	o.ReadProfile += fmt.Sprintf(";repair-policy=5;version=%s;only=%s", f.WarcWriterConfigFlags.WarcVersion(), only)
	if !f.WarcRecordOptionFlags.StrictValidation() && !f.WarcRecordOptionFlags.LenientValidation() {
		o.configureRepair(o.WarcRecordOptions)
	} else {
		o.WarcRecordOptions = append(repairOptions(), o.WarcRecordOptions...)
		o.WarcRecordOptions = append(o.WarcRecordOptions, gowarc.WithRepairReporting(), gowarc.WithLegacyChunkedDigest(true))
	}
	return o, nil
}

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

func NewCmdRepair() *cobra.Command {
	flags := NewRepairFlags()
	cmd := &cobra.Command{
		Use:   "repair FILE/DIR ...",
		Short: "Correct records using their own bytes",
		Long: `Preserve each record's WARC version by default. Verified corrections are warnings.
By default repair replaces calculable mismatched digests and fails on unresolved errors.
Use --only=legacy-chunked-digest to correct verified historical labels alone.
With --only, dependent lengths and digests are maintained automatically.
A valid zero-padded length is preserved. Ambiguous boundaries cannot be repaired.
Unresolved validation errors cause exit 1 even outside the selection.
Complete unparsed blocks are retained with a warning. Use --only=syntax
or --only=warc-fields to request embedded line ending repairs.
Validate the output before deduplication.
Use recover for linked donors and revisits.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !flag.Explicit(cmd, flag.OutputDir) {
				return errors.New("repair requires --output-dir")
			}
			o, err := flags.ToRepairOptions(cmd)
			if err != nil {
				return err
			}
			return o.Execute(cmd, args, o.Run)
		},
		ValidArgsFunction: flag.SuffixCompletionFn,
	}

	flags.AddFlags(cmd)
	return cmd
}

func (o *RepairOptions) Run(ctx context.Context) error {
	runner := o.Runner()
	slog.Info("Starting repair", "only", o.only.String())
	runner.Publication = conversion.PublishWithRecordErrors
	return runner.Run(ctx, o.Paths, o.handleFile)
}

func (o *RepairOptions) handleFile(ctx context.Context, fs afero.Fs, path string, getWriter conversion.GetWriter) (stat.Result, error) {
	warnedRevisit := false
	return o.Input().ProcessFile(ctx, fs, path, getWriter, conversion.WARCProcessor{
		Handle:        o.handleRecord,
		DeferFallback: true,
		MissingDate:   &o.WarcWriterConfig.DefaultTime,
		BeforeRecord: func(record gowarc.Record) {
			if o.only.ChangesDigests() && !warnedRevisit && record.WarcRecord.Type() == gowarc.Revisit {
				slog.Warn("Repair does not update linked revisit digests. Use warc recover --verify-payloads on the collection", "path", path)
				warnedRevisit = true
			}
		},
	})
}

func (o *RepairOptions) handleRecord(warcFileWriter warcwriterconfig.Writer, record gowarc.Record, result stat.Result, salvaged bool) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, record.Close()) }()

	warcRecord := record.WarcRecord
	rebuild := o.RebuildOptions()
	if err := rebuild.CheckVersion(warcRecord); err != nil {
		return err
	}
	if o.verifyOptions != nil && !salvaged {
		return o.selective(warcFileWriter, record, result)
	}
	if !salvaged {
		for _, issue := range record.Validation {
			if syntax, ok := issue.(*gowarc.SyntaxError); ok && !headerLineEnding(syntax) {
				return fmt.Errorf("cannot safely reconstruct WARC header: %w", issue)
			}
		}
	}
	var corrections []*gowarc.RepairedError
	var unresolved []error
	warc.ReportValidation(record, func(issue error) {
		if action, fixed := errors.AsType[*gowarc.RepairedError](issue); fixed {
			corrections = append(corrections, action)
		} else {
			o.Policy.Report(record, result, issue)
			unresolved = append(unresolved, issue)
		}
	})
	raw := warc.RawFallback(record.Validation) || warc.UnparsedHTTP(warcRecord)
	if raw && !salvaged {
		if issue := rawFinding(warcRecord, record.Validation); issue != nil {
			warc.ReportRecovery(record, result, warc.ErrorFrom(record, issue))
		}
	} else if salvaged && raw && !warc.RawFallback(record.Validation) {
		result.AddError(warc.ErrorFrom(record, errors.New("unparsed HTTP block retained")))
	}
	// Digest, ID and length corrections use the reader's measured bytes.
	// Reparse changed block contents or a requested version conversion.
	blockEdited := slices.ContainsFunc(corrections, func(c *gowarc.RepairedError) bool {
		return c.Category == gowarc.RepairWarcFields || c.Category == gowarc.RepairSyntax
	})
	if salvaged || raw && warcRecord.Version() == o.WarcWriterConfig.WarcVersion ||
		o.PreserveVersion && (raw || !blockEdited) {
		if err := conversion.WriteRecord(warcFileWriter, warcRecord, result); err != nil {
			return err
		}
		reportCorrections(record, result, corrections)
		return nil
	}
	rebuilt, findings, err := rebuild.Rebuild(warcRecord, raw, func(src gowarc.WarcRecord, opts []gowarc.WarcRecordOption) gowarc.WarcRecordBuilder {
		opts = append(slices.Clip(opts), gowarc.WithBlockErrorPolicy(gowarc.ErrWarn))
		return gowarc.NewRecordBuilderFromHeader(src.WarcHeader(), opts...)
	})
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, rebuilt.Close()) }()
	for _, finding := range findings {
		issue := warc.ErrorFrom(record, finding)
		// Both passes report unchanged input defects. Count each only once.
		if !consumeFinding(unresolved, finding) {
			o.Policy.Report(record, result, issue)
		}
	}
	if err := conversion.WriteRecord(warcFileWriter, rebuilt, result); err != nil {
		return err
	}
	reportCorrections(record, result, corrections)
	return nil
}
