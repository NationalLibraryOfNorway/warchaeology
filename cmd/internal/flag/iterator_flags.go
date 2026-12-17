// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	SequentialGzip = "sequential-gzip"
	Offset         = "offset"
	OffsetHelp     = `start processing at this byte offset in the input file (default: 0)`

	RecordNum     = "nth"
	RecordNumHelp = `process only the n-th record after filtering`

	Limit     = "limit"
	LimitHelp = `maximum number of records to process; ignored when --nth is set`

	Force     = "force"
	ForceHelp = `scan for the next WARC or gzip signature after unexpected boundary bytes`
)

type WarcIteratorFlags struct {
}

func NewWarcIteratorFlags() WarcIteratorFlags {
	return WarcIteratorFlags{}
}

func (f WarcIteratorFlags) AddFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.Int64P(Offset, "o", 0, OffsetHelp)
	flags.IntP(RecordNum, "n", 0, RecordNumHelp)
	flags.IntP(Limit, "l", 0, LimitHelp)
	flags.BoolP(Force, "f", false, ForceHelp)
}

func (f WarcIteratorFlags) Offset() int64 {
	return viper.GetInt64(Offset)
}

func (f WarcIteratorFlags) RecordNum() int {
	return viper.GetInt(RecordNum)
}

func (f WarcIteratorFlags) Limit() int {
	return viper.GetInt(Limit)
}

func (f WarcIteratorFlags) Force() bool {
	return viper.GetBool(Force)
}

// AddSequentialGzip is only for commands that never persist input offsets.
func (f WarcIteratorFlags) AddSequentialGzip(cmd *cobra.Command) {
	cmd.Flags().Bool(SequentialGzip, false, "read gzip members as one decompressed WARC stream (uncompressed positions, incompatible with nonzero --offset). --limit and --nth can skip gzip trailer checks")
}

func (f WarcIteratorFlags) SequentialGzip() bool { return viper.GetBool(SequentialGzip) }
