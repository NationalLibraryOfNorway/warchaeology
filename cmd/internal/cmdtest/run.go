// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmdtest

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
)

func Run(t *testing.T, cmd *cobra.Command, out io.Writer, args ...string) error {
	t.Helper()
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(t.Context())
}
