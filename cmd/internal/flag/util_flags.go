// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"fmt"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	MinDiskFree     = "min-disk-free"
	MinDiskFreeHelp = `minimum free disk space required to continue writing WARC output`
)

type UtilFlags struct {
}

func (u UtilFlags) AddFlags(cmd *cobra.Command) {
	cmd.Flags().String(MinDiskFree, "1GB", MinDiskFreeHelp)
}

func SizeValue(name string) (bytesize.Size, error) {
	size, err := bytesize.Parse(viper.GetString(name))
	if err != nil {
		return 0, fmt.Errorf("--%s: %w", name, err)
	}
	return size, nil
}

func (u UtilFlags) MinFreeDisk() (bytesize.Size, error) {
	return SizeValue(MinDiskFree)
}
