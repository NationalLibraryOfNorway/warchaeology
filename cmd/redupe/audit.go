// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	auditcmd "github.com/nationallibraryofnorway/warchaeology/v10/cmd/audit"
	recovercmd "github.com/nationallibraryofnorway/warchaeology/v10/cmd/recover"
	"github.com/spf13/cobra"
)

// Deprecated: use cmd/audit.NewCmdAudit.
func NewCmdAudit() *cobra.Command { return auditcmd.NewCmdAudit() }

// Deprecated: use cmd/recover.NewCmdRecover.
func NewCmdRecover() *cobra.Command { return recovercmd.NewCmdRecover() }
