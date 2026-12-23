// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"

	"github.com/nationallibraryofnorway/warchaeology/v7/cmd"
)

var (
	version = "dirty"
	commit  = "none"
	date    = "unknown"
)

func main() {
	app := cmd.NewApplication(version, commit, date)
	if err := app.Execute(); err != nil {
		os.Exit(1)
	}
}
