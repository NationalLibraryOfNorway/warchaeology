// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/audit"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/cat"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/console"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/convert"
	convertwarc "github.com/nationallibraryofnorway/warchaeology/v10/cmd/convert/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/dedup"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/ls"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/recover"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/redupe"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/serve"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/validate"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/version"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/zipnum"
	"github.com/spf13/cobra"
)

func newRootCommand(initialize func(*cobra.Command, []string) error) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "warc",
		Short: "A tool for handling warc files",
		Long: `Validate records with validate, or inspect revisit resolution across a collection with audit.
Use convert warc to rewrite with different output settings, repair to correct individual records,
and recover to stage and verify a recovered collection. Dedup writes eligible captures as revisits.
Redupe builds independently replayable periods. Preview with redupe --audit and retain work with --index-dir.`,
		PersistentPreRunE: initialize,
	}

	flag.AddPersistentFlags(cmd)
	cmd.AddCommand(
		audit.NewCmdAudit(),
		cat.NewCmdCat(),
		console.NewCmdConsole(),
		convert.NewCmdConvert(),
		dedup.NewCmdDedup(),
		index.NewCmdIndex(),
		ls.NewCmdList(),
		recover.NewCmdRecover(),
		redupe.NewCmdRedupe(),
		convertwarc.NewCmdRepair(),
		serve.NewCmdServe(),
		validate.NewCmdValidate(),
		version.NewCmdVersion(),
		zipnum.NewCmdZipnum(),
	)
	return cmd
}
