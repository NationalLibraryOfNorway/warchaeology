// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"fmt"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/conversion"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func AddTailFlag(cmd *cobra.Command) {
	cmd.Flags().String("incomplete-tail", string(conversion.Reject), "handle a damaged final record (reject, drop, salvage). Successful drop or salvage warns and exits 0 unless other errors occur")
}

func TailFromFlags() (conversion.TailPolicy, error) {
	p := conversion.TailPolicy(viper.GetString("incomplete-tail"))
	switch p {
	case conversion.Reject, conversion.Drop, conversion.Salvage:
		return p, nil
	default:
		return "", fmt.Errorf("invalid --incomplete-tail %q (expected reject, drop or salvage)", p)
	}
}
