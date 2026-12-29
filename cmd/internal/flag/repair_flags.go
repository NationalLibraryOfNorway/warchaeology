// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	Repair     = "repair"
	RepairHelp = `deprecated: attempt record repair (see warc repair and dedup --add-missing-digests)`
)

type RepairFlags struct {
	standalone bool
}

func NewRepairFlags(standalone bool) RepairFlags {
	return RepairFlags{standalone: standalone}
}

func (r RepairFlags) Standalone() bool {
	return r.standalone
}

func (r RepairFlags) AddFlags(cmd *cobra.Command) {
	if r.standalone {
		AddOnlyFlag(cmd)
		return
	}
	cmd.Flags().BoolP(Repair, "R", false, RepairHelp)
}

func (r RepairFlags) Enabled() bool {
	return r.standalone || viper.GetBool(Repair)
}

func (r RepairFlags) ToWarcRecordOptions() []gowarc.WarcRecordOption {
	if !r.Enabled() {
		return nil
	}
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
