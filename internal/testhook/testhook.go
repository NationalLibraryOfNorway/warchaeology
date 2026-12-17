// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

// Package testhook runs native hook subprocesses using the calling test binary.
package testhook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const modeEnv = "WARCHAEOLOGY_TEST_HOOK"

// Executable selects the behavior of subsequent hook invocations in this test.
func Executable(t testing.TB, mode string) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(modeEnv, mode)
	return path
}

// Main dispatches hook invocations before the test runner parses its flags.
func Main(m *testing.M, run func(mode string) error) {
	mode := os.Getenv(modeEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	if err := run(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// FailSecondClose rejects the second publication once, allowing a retry.
func FailSecondClose() error {
	dir := os.Getenv("TEST_HOOK_DIR")
	for _, marker := range []string{"first", "failed"} {
		err := os.Mkdir(filepath.Join(dir, marker), 0700)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if marker == "failed" {
			return errors.New("second close rejected")
		}
		return nil
	}
	return nil
}

// WaitFor waits for a marker shared by separate hook processes.
func WaitFor(ctx context.Context, path string) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil || !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", path, ctx.Err())
		case <-ticker.C:
		}
	}
}
