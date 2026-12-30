// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/nationallibraryofnorway/warchaeology/v10/cmd"
)

var (
	version = "dirty"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return cmd.NewApplication(version, commit, date).ExecuteContext(ctx)
}
