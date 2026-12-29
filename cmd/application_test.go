// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/version"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestLoggerCommandLifecycle(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	dir := t.TempDir()
	path := filepath.Join(dir, "repair.log")
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	app := newTestApplication()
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
	app := newTestApplication()
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	var stderr trackedLog
	app.Root.SetErr(&stderr)
	app.Root.SetArgs([]string{"validate", "--log-file", "-", "../testdata/warc/single-record.warc"})
	if err := app.Execute(); err != nil {
		t.Fatal(err)
	}
	if slog.Default() != previous || log.Writer() != writer || log.Flags() != flags {
		t.Fatal("command left logging redirected to borrowed stderr")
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
		app := newTestApplication()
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
			app := newTestApplication()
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
			app := newTestApplication()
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

func TestApplicationReadOptions(t *testing.T) {
	const modes = "strict: true\nlenient: true\n"
	const offsets = "sequential-gzip: true\noffset: 1\n"
	for _, tc := range []struct {
		name, config string
		env          map[string]string
		args         []string
		wantErr      string
	}{
		{"configured modes", modes, nil, nil, "mutually exclusive"},
		{"environment modes", "", map[string]string{"WARC_STRICT": "true", "WARC_LENIENT": "true"}, nil, "mutually exclusive"},
		{"configured offset", offsets, nil, nil, "nonzero --offset"},
		{"mixed offset", "offset: 1\n", map[string]string{"WARC_SEQUENTIAL_GZIP": "true"}, nil, "nonzero --offset"},
		{"override mode", modes, map[string]string{"WARC_STRICT": "true"}, []string{"--strict=false"}, ""},
		{"override offset", offsets, map[string]string{"WARC_OFFSET": "2"}, []string{"--offset=0"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"WARC_STRICT", "WARC_LENIENT", "WARC_SEQUENTIAL_GZIP", "WARC_OFFSET"} {
				t.Setenv(key, tc.env[key])
			}
			dir := t.TempDir()
			config, path := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "validate.log")
			if err := os.WriteFile(config, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"validate", "../testdata/warc/single-record.warc", "--config", config, "--log-file", path}
			err := executeCaptureCommand(t, append(args, tc.args...)...)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid options opened the log: %v", err)
			}
		})
	}
}

func TestApplicationIgnoresUnrelatedReadOptions(t *testing.T) {
	t.Setenv("WARC_STRICT", "true")
	t.Setenv("WARC_LENIENT", "true")
	t.Setenv("WARC_SEQUENTIAL_GZIP", "true")
	t.Setenv("WARC_OFFSET", "1")
	if err := executeCaptureCommand(t, "version"); err != nil {
		t.Fatal(err)
	}
}

func newTestApplication() *Application {
	return NewApplication("test", "none", "unknown")
}

func TestApplicationVersion(t *testing.T) {
	app := NewApplication("v7.1.2", "abc123", "2026-12-23")
	var out strings.Builder
	app.Root.SetOut(&out)
	app.Root.SetArgs([]string{"--version"})
	if err := app.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "v7.1.2\n" {
		t.Fatalf("unexpected version %q", got)
	}
	if info := version.Version; info.GitCommit != "abc123" || info.BuildDate != "2026-12-23" || version.SoftwareVersion() != "Warchaeology v7.1.2" {
		t.Fatalf("unexpected build metadata %+v", info)
	}
}

func TestApplicationExecutionContext(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	app := newTestApplication()
	app.Root.SetErr(io.Discard)
	app.Root.SilenceUsage = true
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "first"))
	defer cancel()
	parent := &cobra.Command{Use: "parent"}
	parent.AddCommand(&cobra.Command{
		Use: "child",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Context().Value(key{}) == "first" {
				cancel()
			}
			return cmd.Context().Err()
		},
	})
	app.Root.AddCommand(parent)
	path := filepath.Join(t.TempDir(), "test.log")
	app.Root.SetArgs([]string{"parent", "child", "--log-file", path})
	if err := app.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := app.Execute(); err != nil {
		t.Fatalf("second execution inherited cancellation: %v", err)
	}
}

func TestApplicationCanceledInput(t *testing.T) {
	for _, name := range []string{"cat", "ls", "validate", "convert warc", "repair", "dedup"} {
		t.Run(name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			app := newTestApplication()
			app.Root.SetErr(io.Discard)
			app.Root.SilenceUsage = true
			args := strings.Fields(name)
			out := t.TempDir()
			if name == "convert warc" || name == "repair" || name == "dedup" {
				args = append(args, "--output-dir", out, "--min-disk-free=0")
			}
			if name == "dedup" {
				args = append(args, "--index-dir", t.TempDir(), "--min-index-disk-free=0")
			}
			app.Root.SetArgs(append(args, "../testdata/warc/single-record.warc"))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := app.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
			if files, err := os.ReadDir(out); err != nil || len(files) != 0 {
				t.Fatalf("unexpected output after cancellation: %v, %v", files, err)
			}
		})
	}
}
