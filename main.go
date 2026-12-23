// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"

	"github.com/nationallibraryofnorway/warchaeology/v7/cmd"
	cmdversion "github.com/nationallibraryofnorway/warchaeology/v7/internal/version"
)

var (
	version = "dirty"
	commit  = "none"
	date    = "unknown"
)

func main() {
	app := cmd.NewApplication()

	cmdversion.Set(version, commit, date)
	app.Root.Version = cmdversion.Version.GitVersion
	app.Root.SetVersionTemplate(`{{printf "%s\n" .Version}}`)

	if err := app.Execute(); err != nil {
		os.Exit(1)
	}
}
