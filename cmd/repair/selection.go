// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package repair

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

var categories = []struct {
	name        gowarc.RepairCategory
	description string
	option      func(bool) gowarc.WarcRecordOption
}{
	{gowarc.RepairLegacyChunkedDigest, "correct verified historical chunked payload labels", gowarc.WithFixLegacyChunkedDigest},
	{gowarc.RepairIncorrectDigests, "replace incorrect digests including legacy labels", gowarc.WithFixDigest},
	{gowarc.RepairMissingDigests, "add missing digests", gowarc.WithAddMissingDigest},
	{gowarc.RepairSyntax, "correct supported syntax errors", gowarc.WithFixSyntaxErrors},
	{gowarc.RepairContentLength, "correct known block lengths", gowarc.WithFixContentLength},
	{gowarc.RepairMissingRecordID, "generate missing record IDs", gowarc.WithAddMissingRecordId},
	{gowarc.RepairWarcFields, "repair embedded WARC fields", gowarc.WithFixWarcFieldsBlockErrors},
}

// selection is empty for unrestricted repair.
type selection map[gowarc.RepairCategory]bool

func (s selection) Has(c gowarc.RepairCategory) bool {
	return len(s) == 0 || s[c] || c == gowarc.RepairLegacyChunkedDigest && s[gowarc.RepairIncorrectDigests]
}

func (s selection) String() string {
	if len(s) == 0 {
		return "all"
	}
	var names []string
	for _, c := range categories {
		if s[c.name] {
			names = append(names, string(c.name))
		}
	}
	return strings.Join(names, ",")
}

func (s selection) Options() []gowarc.WarcRecordOption {
	opts := []gowarc.WarcRecordOption{gowarc.WithRepairReporting()}
	for _, c := range categories {
		opts = append(opts, c.option(s.Has(c.name)))
	}
	return opts
}

func addOnlyFlag(cmd *cobra.Command) {
	var names []string
	for _, c := range categories {
		names = append(names, string(c.name))
	}
	cmd.Flags().StringArray("only", nil, "limit repairs to comma-separated categories (repeatable): "+strings.Join(names, ", "))
	_ = cmd.RegisterFlagCompletionFunc("only", func(_ *cobra.Command, _ []string, value string) ([]string, cobra.ShellCompDirective) {
		var matches []string
		prefix := value[:strings.LastIndex(value, ",")+1]
		for _, c := range categories {
			name := prefix + string(c.name)
			if strings.HasPrefix(name, value) {
				matches = append(matches, name+"\t"+c.description)
			}
		}
		return matches, cobra.ShellCompDirectiveNoFileComp
	})
}

var errEmptySelection = errors.New("--only requires at least one category")

// CheckNullSelection runs after reading the config but before binding --only.
// Viper lists a YAML null in AllKeys even though InConfig and IsSet return
// false. Binding the flag would add the same key even when it was omitted.
func CheckNullSelection(flags *pflag.FlagSet) error {
	if only := flags.Lookup("only"); only != nil && !only.Changed && !viper.IsSet("only") && slices.Contains(viper.AllKeys(), "only") {
		return errEmptySelection
	}
	return nil
}

func readSelection(cmd *cobra.Command) (selection, error) {
	// An empty selection must never default to unrestricted repair.
	if !flag.Explicit(cmd, "only") {
		return nil, nil
	}
	groups := viper.GetStringSlice("only")
	if raw, ok := viper.Get("only").(string); ok {
		groups = []string{raw}
	}
	s := selection{}
	for _, group := range groups {
		for name := range strings.SplitSeq(group, ",") {
			key := gowarc.RepairCategory(strings.TrimSpace(name))
			for _, c := range categories {
				if c.name == key {
					s[key] = true
					break
				}
			}
			if !s[key] {
				return nil, fmt.Errorf("invalid --only category %q", name)
			}
		}
	}
	if len(s) == 0 {
		return nil, errEmptySelection
	}
	if s[gowarc.RepairIncorrectDigests] {
		delete(s, gowarc.RepairLegacyChunkedDigest)
	}
	if viper.GetBool(flag.StrictValidation) || viper.GetBool(flag.LenientValidation) || viper.GetBool(flag.Force) {
		return nil, errors.New("--only conflicts with --strict, --lenient and --force")
	}
	return s, nil
}

// RequestedPayloadRepair identifies explicit digest work blocked by raw fallback.
// Field edits and digest repairs can be selected independently.
func (s selection) RequestedPayloadRepair(r gowarc.WarcRecord) gowarc.RepairCategory {
	h := r.WarcHeader()
	if len(s) == 0 || h.Has(gowarc.WarcSegmentNumber) || r.Type() == gowarc.Revisit || r.Type() == gowarc.Continuation {
		return ""
	}
	fields := strings.HasPrefix(strings.ToLower(h.Get(gowarc.ContentType)), gowarc.ApplicationWarcFields)
	if fields && r.Type() != gowarc.Resource {
		return ""
	}
	if !h.Has(gowarc.WarcPayloadDigest) {
		if s.Has(gowarc.RepairMissingDigests) {
			return gowarc.RepairMissingDigests
		}
	} else if s.Has(gowarc.RepairIncorrectDigests) {
		return gowarc.RepairIncorrectDigests
	} else if !fields && s.Has(gowarc.RepairLegacyChunkedDigest) {
		return gowarc.RepairLegacyChunkedDigest
	}
	return ""
}

// Classify returns the operation responsible for an unresolved finding.
func (s selection) Classify(r gowarc.WarcRecord, err error) gowarc.RepairCategory {
	h := r.WarcHeader()
	switch e := err.(type) {
	case *gowarc.RawBlockFallbackError:
		if strings.HasPrefix(strings.ToLower(h.Get(gowarc.ContentType)), gowarc.ApplicationWarcFields) {
			return gowarc.RepairWarcFields
		}
		if s.Has(gowarc.RepairSyntax) && e.Kind == gowarc.MissingTerminator {
			return gowarc.RepairSyntax
		}
		return "http"
	case *gowarc.SyntaxError:
		return gowarc.RepairSyntax
	case *gowarc.ContentLengthError:
		return gowarc.RepairContentLength
	case *gowarc.HeaderFieldError:
		if !h.Has(gowarc.WarcRecordID) && e.FieldName == gowarc.WarcRecordID && e.Kind == gowarc.MissingRequiredField {
			return gowarc.RepairMissingRecordID
		}
		if e.FieldName == gowarc.WarcBlockDigest || e.FieldName == gowarc.WarcPayloadDigest {
			return gowarc.RepairIncorrectDigests
		}
	}
	if _, ok := errors.AsType[*gowarc.LegacyChunkedDigestError](err); ok {
		return gowarc.RepairLegacyChunkedDigest
	}
	if _, ok := errors.AsType[*gowarc.DigestError](err); ok {
		return gowarc.RepairIncorrectDigests
	}
	return "validation"
}

func (s selection) ChangesDigests() bool {
	return len(s) == 0 || s.Has(gowarc.RepairLegacyChunkedDigest) || s.Has(gowarc.RepairMissingDigests) || s.Has(gowarc.RepairWarcFields) || s.Has(gowarc.RepairSyntax)
}
