// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"

	"github.com/nationallibraryofnorway/warchaeology/v7/cmd/internal/flag"
	"github.com/spf13/cobra"
)

// Application owns the CLI's logging resources. Configure or inspect Root
// directly, then call Execute on the application to ensure cleanup.
type Application struct {
	Root *cobra.Command

	logFile       io.Closer
	restoreLogger func()
}

// NewApplication builds the command tree without opening any files.
func NewApplication() *Application {
	app := &Application{}
	app.Root = app.newRootCommand()
	return app
}

// Execute runs the CLI and releases resources even if a Cobra hook fails.
// Executions must be sequential because logging and Viper use global state.
func (a *Application) Execute() (err error) {
	defer func() {
		if closeErr := a.Close(); closeErr != nil {
			// Cobra has already reported any command error.
			if !a.Root.SilenceErrors {
				a.Root.PrintErrln(closeErr)
			}
			err = errors.Join(err, closeErr)
		}
	}()
	return a.Root.Execute()
}

func (a *Application) initialize(cmd *cobra.Command, _ []string) error {
	if err := loadConfig(cmd.Flags()); err != nil {
		return err
	}
	if err := flag.ValidateReadOptions(cmd.Flags()); err != nil {
		return err
	}
	return a.initLogger(cmd.ErrOrStderr())
}

func (a *Application) initLogger(out io.Writer) error {
	if path := flag.LogFileName(); path != "-" {
		file, err := os.Create(path)
		if err != nil {
			return err
		}
		a.logFile = file
		out = file
	}

	// slog.SetDefault also redirects the standard logger.
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	a.restoreLogger = func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}

	opts := &slog.HandlerOptions{Level: toLogLevel(flag.LogLevel())}
	var handler slog.Handler
	if flag.LogFormat() == "json" {
		handler = slog.NewJSONHandler(out, opts)
	} else {
		handler = slog.NewTextHandler(out, opts)
	}
	slog.SetDefault(slog.New(handler))
	return nil
}

// Close restores the previous logging defaults and closes any owned file.
// It is safe to call before initialization or more than once.
func (a *Application) Close() error {
	if a.restoreLogger != nil {
		a.restoreLogger()
		a.restoreLogger = nil
	}
	if file := a.logFile; file != nil {
		a.logFile = nil
		if err := file.Close(); err != nil {
			return fmt.Errorf("close log file: %w", err)
		}
	}
	return nil
}

func toLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
