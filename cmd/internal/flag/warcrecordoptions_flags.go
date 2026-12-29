// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"fmt"
	"os"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/whatwg-url/url"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

const (
	TempDir     = "tmp-dir"
	TempDirHelp = `directory used for temporary files`

	StrictValidation     = "strict"
	StrictValidationHelp = `fail on the first validation error`

	LenientValidation     = "lenient"
	LenientValidationHelp = `minimize validation for faster, more permissive parsing`

	LaxHostParsing     = "lax-host-parsing"
	LaxHostParsingHelp = `allow lenient host parsing in URL parsing`
)

// ValidateReadOptions checks effective values, including config and environment
// overrides. Only apply rules for options the current command supports.
func ValidateReadOptions(flags *pflag.FlagSet) error {
	var record WarcRecordOptionFlags
	if flags.Lookup(StrictValidation) != nil && record.StrictValidation() && record.LenientValidation() {
		return fmt.Errorf("--%s and --%s are mutually exclusive", StrictValidation, LenientValidation)
	}
	var iterator WarcIteratorFlags
	if flags.Lookup(SequentialGzip) != nil && iterator.SequentialGzip() && iterator.Offset() != 0 {
		return fmt.Errorf("--%s is incompatible with a nonzero --%s", SequentialGzip, Offset)
	}
	return nil
}

type WarcRecordOptionFlags struct {
}

func (f WarcRecordOptionFlags) AddFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String(TempDir, os.TempDir(), TempDirHelp)
	flags.Bool(StrictValidation, false, StrictValidationHelp)
	flags.Bool(LenientValidation, false, LenientValidationHelp)
	cmd.MarkFlagsMutuallyExclusive(StrictValidation, LenientValidation)
	flags.Bool(LaxHostParsing, false, LaxHostParsingHelp)
}

func (f WarcRecordOptionFlags) TempDir() string {
	return viper.GetString(TempDir)
}

func (f WarcRecordOptionFlags) StrictValidation() bool {
	return viper.GetBool(StrictValidation)
}

func (f WarcRecordOptionFlags) LenientValidation() bool {
	return viper.GetBool(LenientValidation)
}

func (f WarcRecordOptionFlags) LaxHostParsing() bool {
	return viper.GetBool(LaxHostParsing)
}

func (f WarcRecordOptionFlags) ToWarcRecordOptions() []gowarc.WarcRecordOption {
	return f.recordOptions(false)
}

func (f WarcRecordOptionFlags) PreservationProfile() string {
	return f.ReadProfile() + ";preservation=2"
}

// ReadProfile identifies the parser and validation rules used for a retained scan.
func (f WarcRecordOptionFlags) ReadProfile() string {
	return fmt.Sprintf("gowarc=7;strict=%t;lenient=%t;lax-host-parsing=%t", f.StrictValidation(), f.LenientValidation(), f.LaxHostParsing())
}

// FullReadOptions retains complete blocks on embedded parse failures.
// Strict reads must expose those failures to the caller.
func (f WarcRecordOptionFlags) FullReadOptions() []gowarc.WarcRecordOption {
	return f.withFallback(f.ToWarcRecordOptions())
}

func (f WarcRecordOptionFlags) withFallback(opts []gowarc.WarcRecordOption) []gowarc.WarcRecordOption {
	if !f.StrictValidation() {
		opts = append(opts, gowarc.WithRawBlockFallback())
	}
	return opts
}

// IndexRecordOptions keeps protocol blocks available for capture metadata extraction.
func (f WarcRecordOptionFlags) IndexRecordOptions() []gowarc.WarcRecordOption {
	return f.withFallback(f.recordOptions(true))
}

func (f WarcRecordOptionFlags) recordOptions(parseBlocks bool) []gowarc.WarcRecordOption {
	options := []gowarc.WarcRecordOption{
		gowarc.WithBufferTmpDir(f.TempDir()),
	}
	if f.LenientValidation() {
		if parseBlocks {
			// gowarc caches the block during spec validation. Keep it readable after Next returns.
			options = append(options, gowarc.WithSyntaxErrorPolicy(gowarc.ErrIgnore), gowarc.WithSpecViolationPolicy(gowarc.ErrWarn), gowarc.WithUnknownRecordTypePolicy(gowarc.ErrIgnore))
		} else {
			options = append(options, gowarc.WithNoValidation())
		}
	}
	if f.StrictValidation() {
		options = append(options, gowarc.WithStrictValidation(), gowarc.WithBlockErrorPolicy(gowarc.ErrFail))
	}
	if f.LaxHostParsing() {
		options = append(options, gowarc.WithUrlParserOptions(url.WithLaxHostParsing()))
	}
	return options
}

const LegacyChunkedDigest = "legacy-chunked-digest"

func (f WarcRecordOptionFlags) AddLegacyFlag(cmd *cobra.Command, help string) {
	cmd.Flags().Bool(LegacyChunkedDigest, false, help)
	cmd.MarkFlagsMutuallyExclusive(LegacyChunkedDigest, StrictValidation)
	cmd.MarkFlagsMutuallyExclusive(LegacyChunkedDigest, LenientValidation)
}

func (f WarcRecordOptionFlags) LegacyMode() (bool, error) {
	enabled := viper.GetBool(LegacyChunkedDigest)
	if enabled && (f.StrictValidation() || f.LenientValidation()) {
		return false, fmt.Errorf("--%s cannot be combined with --strict or --lenient", LegacyChunkedDigest)
	}
	return enabled, nil
}
