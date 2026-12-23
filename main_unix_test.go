// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServerShutdownOnSignal(t *testing.T) {
	if dir := os.Getenv("TEST_SERVE_CHILD_DIR"); dir != "" {
		os.Args = []string{"warc", "serve", "--address=127.0.0.1:0", "--index-dir", dir, "--log-level=info", "--log-file=-"}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerShutdownOnSignal$")
	child.Env = append(os.Environ(), "TEST_SERVE_CHILD_DIR="+t.TempDir())
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stdout = os.Stdout
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	sent := false
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		t.Log(scanner.Text())
		if !sent && strings.Contains(scanner.Text(), "Serving captures") {
			if err := child.Process.Signal(syscall.SIGTERM); err != nil {
				t.Error(err)
			}
			sent = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Error(err)
	}
	if err := child.Wait(); err != nil || !sent {
		t.Fatalf("server exit = %v, sent SIGTERM = %t", err, sent)
	}
}
