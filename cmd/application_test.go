// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestLoggerCommandLifecycle(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	dir := t.TempDir()
	path := filepath.Join(dir, "repair.log")
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	app := NewApplication()
	root := app.Root
	root.SilenceErrors, root.SilenceUsage = true, true
	valid := "../testdata/warc/single-record.warc"
	invalid := filepath.Join(dir, "broken.warc")
	if err := os.WriteFile(invalid, []byte("WARC/1.1\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{valid, invalid, valid, invalid} {
		root.SetArgs([]string{"validate", "--log-file", path, input})
		if err := app.Execute(); (err == nil) != (input == valid) {
			t.Fatalf("validate %s: %v", input, err)
		}
		if slog.Default() != previous || log.Writer() != writer || log.Flags() != flags {
			t.Fatal("command did not restore logging defaults")
		}
		if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "Total") {
			t.Fatalf("log %q, error %v", data, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	root.SetArgs([]string{"validate", "--log-file", dir, valid})
	if err := app.Execute(); err == nil {
		t.Fatal("expected error opening directory as log")
	}
}

func TestLoggerBorrowsStderr(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	app := NewApplication()
	var stderr trackedLog
	app.Root.SetErr(&stderr)
	app.Root.SetArgs([]string{"validate", "--log-file", "-", "../testdata/warc/single-record.warc"})
	if err := app.Execute(); err != nil {
		t.Fatal(err)
	}
	if stderr.closes != 0 || stderr.Len() == 0 {
		t.Fatalf("stderr: closes=%d bytes=%d", stderr.closes, stderr.Len())
	}
}

type trackedLog struct {
	strings.Builder
	closes int
	err    error
}

func (w *trackedLog) Close() error {
	w.closes++
	return w.err
}

func TestApplicationCloseError(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	runErr, closeErr := errors.New("command failed"), errors.New("close failed")
	for _, result := range []error{nil, runErr} {
		app := NewApplication()
		var diagnostics strings.Builder
		app.Root.SetErr(&diagnostics)
		app.Root.SilenceUsage = true
		file := &trackedLog{err: closeErr}
		app.Root.AddCommand(&cobra.Command{Use: "test", RunE: func(*cobra.Command, []string) error {
			app.logFile = file
			return result
		}})
		app.Root.SetArgs([]string{"test", "--log-file", "-"})
		err := app.Execute()
		if !errors.Is(err, closeErr) || (result != nil && !errors.Is(err, result)) {
			t.Fatalf("run=%v: err=%v", result, err)
		}
		if strings.Count(diagnostics.String(), closeErr.Error()) != 1 ||
			(result != nil && strings.Count(diagnostics.String(), runErr.Error()) != 1) {
			t.Fatalf("unexpected diagnostics: %q", diagnostics.String())
		}
		if err := app.Close(); err != nil || file.closes != 1 {
			t.Fatalf("second close: err=%v closes=%d", err, file.closes)
		}
	}
}

func TestApplicationEarlyExit(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"flags", []string{"--unknown"}},
		{"config", []string{"--config", filepath.Join(dir, "missing.yaml")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			app := NewApplication()
			app.Root.SilenceUsage, app.Root.SilenceErrors = true, true
			path := filepath.Join(dir, "test.log")
			app.Root.SetArgs(append([]string{"validate", "--log-file", path}, tc.args...))
			if err := app.Execute(); err == nil {
				t.Fatal("expected command error")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected log file: %v", err)
			}
		})
	}
}

func TestApplicationCleanupAfterInitialization(t *testing.T) {
	for _, name := range []string{"pre-run", "panic"} {
		t.Run(name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			app := NewApplication()
			previous := slog.Default()
			path := filepath.Join(t.TempDir(), "test.log")
			failure := errors.New("test failure")
			var file *os.File
			app.Root.AddCommand(&cobra.Command{
				Use: "test",
				PreRunE: func(*cobra.Command, []string) error {
					file = app.logFile.(*os.File)
					if name == "pre-run" {
						return failure
					}
					return nil
				},
				RunE: func(*cobra.Command, []string) error { panic(failure) },
			})
			app.Root.SetArgs([]string{"test", "--log-file", path})
			app.Root.SetErr(io.Discard)
			app.Root.SilenceUsage = true
			if name == "panic" {
				func() {
					defer func() {
						if got := recover(); got != failure {
							t.Fatalf("unexpected panic: %v", got)
						}
					}()
					_ = app.Execute()
				}()
			} else if err := app.Execute(); err != failure {
				t.Fatalf("pre-run error = %v", err)
			}
			if slog.Default() != previous {
				t.Fatal("logger not restored")
			}
			// Stat on a closed Windows handle can return a native error instead of os.ErrClosed.
			if _, err := file.WriteString("after cleanup"); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("write after cleanup: got %v, want os.ErrClosed", err)
			}
		})
	}
}
