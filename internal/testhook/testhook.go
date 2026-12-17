// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

// Package testhook runs native hook subprocesses using the calling test binary.
package testhook

import (
	"fmt"
	"os"
	"testing"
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
