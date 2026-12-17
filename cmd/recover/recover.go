// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package recover

import (
	"context"
	"errors"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/auditcommand"
	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/recovery"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const verifyPayloads = "verify-payloads"

const outputDirHelp = "stage verified recovery in a fresh directory"

type RecoverFlags struct {
	auditcommand.Flags
}

func (f RecoverFlags) AddFlags(cmd *cobra.Command) {
	f.Flags.AddFlags(cmd)
	cmd.Flags().String(flag.OutputDir, "", outputDirHelp)
	cmd.Flags().Bool(verifyPayloads, false, "verify payloads throughout the inputs and staged collection")
	cmd.Flags().IntP(flag.Concurrency, "c", min(4, runtime.GOMAXPROCS(0)), "number of input files to scan in parallel for reference checks")
}

func (f RecoverFlags) ToRecoverOptions() RecoverOptions {
	return RecoverOptions{
		CommonOptions:  f.ToCommonOptions(),
		Destination:    viper.GetString(flag.OutputDir),
		Backups:        f.RecoverySources(),
		VerifyPayloads: viper.GetBool(verifyPayloads),
		Concurrency:    viper.GetInt(flag.Concurrency),
	}
}

type RecoverOptions struct {
	auditcommand.CommonOptions
	Destination    string
	Backups        []string
	VerifyPayloads bool
	Concurrency    int
}

func NewCmdRecover() *cobra.Command {
	var flags RecoverFlags
	cmd := &cobra.Command{
		Use:   "recover COLLECTION",
		Short: "Restore missing revisit targets and correct payload digests in deduplicated WARCs",
		Long: `Recover a deduplicated WARC collection when a revisit points to a missing
capture or its payload digest disagrees with the stored bytes. A revisit refers
to an earlier record (the donor) for its payload. Give COLLECTION as the root
directory of the surviving WARCs, including older files that may contain donors.

Recover scans .warc and .warc.gz files recursively. It can correct legacy
digests that included HTTP chunk framing. Supply --recovery-source to search a
backup for a missing donor, or --originals to replace a faulty revisit with a
verified original capture.

Choose a new --output-dir outside the inputs. Recover copies the surviving
WARCs, applies the repairs, and verifies the staged collection before publishing
it there. By default it checks references and verifies the bytes used for
repairs. Use --verify-payloads for collection-wide payload checks and to report
digest-only candidates. If verification finds unresolved revisits, the command
exits nonzero and reports the staging directory. The JSON report goes to stdout
by default.`,
		Example: "  warc recover surviving/ --recovery-source backups/ --output-dir recovered/ --report recovery.json",
		Args:    cobra.ExactArgs(1),
		PreRunE: auditcommand.BindStandaloneFlags,
		RunE: func(cmd *cobra.Command, args []string) error {
			options := flags.ToRecoverOptions()
			options.Complete(cmd, args)
			if options.Concurrency < 1 {
				return errors.New("--concurrency must be at least 1")
			}
			if err := options.Validate(); err != nil {
				return err
			}

			cmd.SilenceUsage = true
			return options.Run(cmd.Context())
		},
	}
	flags.AddFlags(cmd)
	return cmd
}

func (o RecoverOptions) Validate() error {
	if o.Destination == "" {
		return errors.New("recover requires --output-dir")
	}
	return nil
}

func (o RecoverOptions) Run(ctx context.Context) (err error) {
	if err := o.Validate(); err != nil {
		return err
	}
	if err := o.resolvePaths(); err != nil {
		return err
	}

	workspace, err := auditcommand.OpenWorkspace()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, workspace.Close()) }()

	if o.Concurrency == 0 {
		o.Concurrency = min(4, runtime.GOMAXPROCS(0))
	}
	workspace.Collection, err = audit.OpenRecoveryInventory(filepath.Join(workspace.Dir, "collection"), o.VerifyPayloads, o.Concurrency)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	settings := recovery.Options{
		Root: o.CollectionRoot, Work: workspace.Dir, Destination: o.Destination,
		Originals: o.Originals, Backups: o.Backups, VerifyPayloads: o.VerifyPayloads, Concurrency: o.Concurrency,
	}
	if err := recovery.Recover(ctx, settings, workspace.Collection); err != nil {
		return err
	}

	return workspace.WriteReport(o.Report, o.Out)
}

func (o *RecoverOptions) resolvePaths() error {
	roots, err := o.ResolveRoots()
	if err != nil {
		return err
	}

	var backups []string
	for _, path := range o.Backups {
		root, err := auditcommand.InputRoot(path)
		if err != nil {
			return err
		}
		backups = append(backups, root)
	}

	roots = append(roots, backups...)
	destination, err := auditcommand.FreshPath(o.Destination, roots)
	if err != nil {
		return err
	}
	o.Backups = backups
	o.Destination = destination
	o.Report, err = auditcommand.FreshPath(o.Report, append(roots, destination))
	return err
}
