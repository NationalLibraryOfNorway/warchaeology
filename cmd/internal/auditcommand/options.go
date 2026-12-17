// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package auditcommand

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	Originals          = "originals"
	OriginalsHelp      = "directory containing original captures"
	Report             = "report"
	ReportHelp         = "new JSON report file (default stdout)"
	RecoverySource     = "recovery-source"
	RecoverySourceHelp = "backup WARC directory (repeatable)"
)

type Flags struct{}

func (Flags) AddFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String(Originals, "", OriginalsHelp)
	flags.String(Report, "", ReportHelp)
	flags.StringArray(RecoverySource, nil, RecoverySourceHelp)
}

func (Flags) RecoverySources() []string {
	return viper.GetStringSlice(RecoverySource)
}

func (Flags) ToCommonOptions() CommonOptions {
	return CommonOptions{
		Originals: viper.GetString(Originals),
		Report:    viper.GetString(Report),
	}
}

// The exported subcommands can also run directly, without the root command's configuration hook.
func BindStandaloneFlags(cmd *cobra.Command, _ []string) error {
	if cmd.HasParent() {
		return nil
	}
	return viper.BindPFlags(cmd.Flags())
}

type CommonOptions struct {
	CollectionRoot string
	Originals      string
	Report         string
	Out            io.Writer
}

func (o *CommonOptions) Complete(cmd *cobra.Command, args []string) {
	o.CollectionRoot = args[0]
	o.Out = cmd.OutOrStdout()
}

func (o *CommonOptions) ResolveRoots() ([]string, error) {
	root, err := InputRoot(o.CollectionRoot)
	if err != nil {
		return nil, err
	}
	o.CollectionRoot = root
	if o.Originals == "" {
		return []string{root}, nil
	}
	originals, err := InputRoot(o.Originals)
	if err != nil {
		return nil, err
	}
	o.Originals = originals
	return []string{root, originals}, nil
}

func InputRoot(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("expected collection directory: %s", p)
	}
	return p, nil
}

func FreshPath(path string, roots []string) (string, error) {
	if path == "" {
		return "", nil
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	p = filepath.Join(parent, filepath.Base(p))
	for _, root := range roots {
		rel, err := filepath.Rel(root, p)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return "", fmt.Errorf("output overlaps input: %s", p)
		}
	}
	if _, err = os.Lstat(p); err == nil {
		return "", fmt.Errorf("destination already exists: %s", p)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return p, nil
}
