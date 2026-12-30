// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/internal/flag"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/repair"
	cmdversion "github.com/nationallibraryofnorway/warchaeology/v10/internal/version"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// Application owns the CLI's logging resources. Configure or inspect Root
// directly, then call Execute on the application to ensure cleanup.
type Application struct {
	Root *cobra.Command

	logFile       io.Closer
	restoreLogger func()
}

// NewApplication builds the command tree without opening any files.
func NewApplication(version, commit, date string) *Application {
	cmdversion.Set(version, commit, date)

	app := &Application{}
	app.Root = newRootCommand(app.initialize)
	app.Root.Version = version
	app.Root.SetVersionTemplate(`{{printf "%s\n" .Version}}`)
	return app
}

// Execute runs the CLI and releases resources even if a Cobra hook fails.
// Executions must be sequential because logging and Viper use global state.
func (a *Application) Execute() error {
	return a.ExecuteContext(context.Background())
}

// ExecuteContext runs the CLI with caller-provided cancellation.
func (a *Application) ExecuteContext(ctx context.Context) (err error) {
	defer func() {
		if closeErr := a.Close(); closeErr != nil {
			// Cobra has already reported any command error.
			if !a.Root.SilenceErrors {
				a.Root.PrintErrln(closeErr)
			}
			err = errors.Join(err, closeErr)
		}
	}()
	return a.Root.ExecuteContext(ctx)
}

func (a *Application) initialize(cmd *cobra.Command, _ []string) error {
	// Cobra only inherits the root context on the first execution of a subcommand.
	cmd.SetContext(cmd.Root().Context())
	if err := loadConfig(cmd.Flags()); err != nil {
		return err
	}
	if err := flag.ValidateReadOptions(cmd.Flags()); err != nil {
		return err
	}
	return a.initLogger(cmd.ErrOrStderr())
}

func loadConfig(flags *pflag.FlagSet) error {
	viper.SetEnvPrefix("WARC")
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()
	if err := viper.BindPFlag(flag.ConfigFlag, flags.Lookup(flag.ConfigFlag)); err != nil {
		return err
	}
	if err := loadConfigFile(); err != nil {
		return err
	}
	if err := repair.CheckNullSelection(flags); err != nil {
		return err
	}
	return viper.BindPFlags(flags)
}

func loadConfigFile() error {
	if viper.IsSet(flag.ConfigFlag) {
		viper.SetConfigFile(flag.Config())
		return viper.ReadInConfig()
	}

	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current working directory: %w", err)
	}
	viper.AddConfigPath(workingDirectory)
	if userConfigDir, err := os.UserConfigDir(); err == nil {
		viper.AddConfigPath(filepath.Join(userConfigDir, "warc"))
	}
	for _, root := range systemConfigRoots() {
		viper.AddConfigPath(filepath.Join(root, "warc"))
	}

	// Only an implicitly discovered configuration is optional.
	err = viper.ReadInConfig()
	if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); ok {
		return nil
	}
	return err
}

func systemConfigRoots() []string {
	switch runtime.GOOS {
	case "windows":
		if root := os.Getenv("PROGRAMDATA"); root != "" {
			return []string{root}
		}
		return nil
	case "darwin", "ios":
		return []string{"/Library/Application Support"}
	default:
		raw := os.Getenv("XDG_CONFIG_DIRS")
		if raw == "" {
			return []string{"/etc/xdg"}
		}
		var roots []string
		for _, root := range filepath.SplitList(raw) {
			if filepath.IsAbs(root) {
				roots = append(roots, root)
			}
		}
		return roots
	}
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
