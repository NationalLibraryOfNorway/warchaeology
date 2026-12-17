// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/auditcommand"
	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/recover"
	"github.com/nationallibraryofnorway/warchaeology/v7/internal/audit"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	RepairTo       = "repair-to"
	RepairToHelp   = "deprecated: use warc recover --output-dir"
	verifyPayloads = "verify-payloads"
)

type AuditFlags struct {
	auditcommand.Flags
}

func (f AuditFlags) AddFlags(cmd *cobra.Command) {
	f.Flags.AddFlags(cmd)
	cmd.Flags().String(RepairTo, "", RepairToHelp)
	cmd.Flags().Bool(verifyPayloads, false, "verify payloads and include detailed audit findings")
	cmd.Flags().IntP(flag.Concurrency, "c", min(4, runtime.GOMAXPROCS(0)), "number of input files to scan in parallel for reference checks")
}

func (AuditFlags) RepairTo() string {
	return viper.GetString(RepairTo)
}

type AuditOptions struct {
	auditcommand.CommonOptions
	VerifyPayloads bool
	Concurrency    int
}

func NewCmdAudit() *cobra.Command {
	var flags AuditFlags
	cmd := &cobra.Command{
		Use:     "audit COLLECTION",
		Short:   "Check revisit targets, optionally verifying payloads and comparing originals",
		Args:    cobra.ExactArgs(1),
		PreRunE: auditcommand.BindStandaloneFlags,
		RunE: func(cmd *cobra.Command, args []string) error {
			common := flags.ToCommonOptions()
			common.Complete(cmd, args)
			destination := flags.RepairTo()
			backups := flags.RecoverySources()
			cmd.SilenceUsage = true

			if viper.GetInt(flag.Concurrency) < 1 {
				return errors.New("--concurrency must be at least 1")
			}
			// Older scripts can request recovery through the audit command.
			if destination != "" {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "deprecated: audit --repair-to; use warc recover --output-dir")
				options := recover.RecoverOptions{
					CommonOptions:  common,
					Destination:    destination,
					Backups:        backups,
					VerifyPayloads: viper.GetBool(verifyPayloads),
					Concurrency:    viper.GetInt(flag.Concurrency),
				}
				return options.Run(cmd.Context())
			}
			if len(backups) > 0 {
				return errors.New("--recovery-source requires --repair-to")
			}

			options := AuditOptions{
				CommonOptions:  common,
				VerifyPayloads: viper.GetBool(verifyPayloads),
				Concurrency:    viper.GetInt(flag.Concurrency),
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer cancel()
			return options.Run(ctx)
		},
	}
	flags.AddFlags(cmd)
	return cmd
}

func (o AuditOptions) Run(ctx context.Context) (err error) {
	roots, err := o.ResolveRoots()
	if err != nil {
		return err
	}
	o.Report, err = auditcommand.FreshPath(o.Report, roots)
	if err != nil {
		return err
	}

	if !o.VerifyPayloads && o.Originals == "" {
		concurrency := o.Concurrency
		if concurrency == 0 {
			concurrency = min(4, runtime.GOMAXPROCS(0))
		}
		if o.Report == "" {
			return audit.CheckReferences(ctx, o.CollectionRoot, concurrency, o.Out)
		}
		f, err := os.OpenFile(o.Report, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		return errors.Join(audit.CheckReferences(ctx, o.CollectionRoot, concurrency, f), f.Sync(), f.Close())
	}

	workspace, err := auditcommand.OpenWorkspace()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, workspace.Close()) }()

	if err := workspace.Scan(ctx, o.CollectionRoot, o.Originals); err != nil {
		return err
	}

	if err := workspace.Collection.Examine(ctx, workspace.Originals, nil); err != nil {
		return err
	}

	return workspace.WriteReport(o.Report, o.Out)
}
