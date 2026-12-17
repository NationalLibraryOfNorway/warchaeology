// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package dedup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
	auditcmd "github.com/nationallibraryofnorway/warchaeology/v5/cmd/audit"
	"github.com/nationallibraryofnorway/warchaeology/v5/cmd/internal/cmdtest"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/audit"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/testhook"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warctest"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/warcwriterconfig"
	"github.com/spf13/afero"
	"github.com/spf13/viper"
)

func TestMain(m *testing.M) {
	testhook.Main(m, runHook)
}

func runHook(_ string) error {
	dir := os.Getenv("DEDUP_TEST_SYNC")
	wait := func(name string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return testhook.WaitFor(ctx, filepath.Join(dir, name))
	}
	src := filepath.Base(os.Getenv("WARC_SRC_FILE_NAME"))
	switch os.Getenv("WARC_HOOK_TYPE") {
	case "OpenInputFile":
		switch filepath.Base(os.Getenv("WARC_FILE_NAME")) {
		case "revisit.warc":
			return wait("claimed")
		case "skip.warc":
			os.Exit(10)
		}
	case "OpenOutputFile":
		if src == "donor.warc" {
			if err := os.WriteFile(filepath.Join(dir, "claimed"), nil, 0600); err != nil {
				return err
			}
			return wait("revisit-published")
		}
	case "CloseOutputFile":
		if src == "revisit.warc" {
			return os.WriteFile(filepath.Join(dir, "revisit-published"), nil, 0600)
		}
		if src == "donor.warc" && os.Getenv("DEDUP_TEST_FAIL") == "1" {
			return errors.New("donor publication failed")
		}
	default:
		return fmt.Errorf("unexpected hook %q", os.Getenv("WARC_HOOK_TYPE"))
	}
	return nil
}

var (
	testDataDir = filepath.Join("..", "..", "testdata")
)

func TestConvertArcFile(t *testing.T) {
	tests := []struct {
		name      string
		wantError bool
	}{
		{
			name: filepath.Join(testDataDir, "warc", "dedup.warc"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filename, err := filepath.Abs(tt.name)
			if err != nil {
				t.Fatalf("failed to get absolute path: %v", err)
			}

			warcWriterConfig, err := warcwriterconfig.New("test",
				warcwriterconfig.WithBufferTmpDir(t.TempDir()),
				warcwriterconfig.WithOutDir(t.TempDir()),
				warcwriterconfig.WithCompress(false),
			)
			if err != nil {
				t.Fatalf("failed to create warc writer config: %v", err)
			}

			digestIndex, err := index.NewDigestIndex(t.TempDir(), false, true)
			if err != nil {
				_ = warcWriterConfig.Close()
				t.Fatalf("failed to create digest index: %v", err)
			}

			o := &DedupOptions{
				WarcWriterConfig: warcWriterConfig,
				DigestIndex:      digestIndex,
			}
			defer testcheck.Close(t, o)

			result, err := o.handleFile(t.Context(), afero.NewOsFs(), filename)
			if err != nil {
				if !tt.wantError {
					t.Fatal(err)
				}
			}
			if !tt.wantError && result.ErrorCount() > 0 {
				for _, err := range result.Errors() {
					t.Error(err)
				}
			} else if tt.wantError && result.ErrorCount() == 0 {
				t.Errorf("readFile() expected error, got none")
			}
		})
	}
}

func TestDedupOptionsCompleteDeterministicSortsPaths(t *testing.T) {
	o := &DedupOptions{Deterministic: true}
	err := o.Complete(nil, []string{"b.warc", "a.warc", "c.warc"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.Paths, []string{"a.warc", "b.warc", "c.warc"}) {
		t.Fatalf("paths not sorted: %+v", o.Paths)
	}
}

func TestOneToOneDonorsAreVisibleBeforePublication(t *testing.T) {
	for _, scenario := range []struct {
		name string
		fail string
	}{
		{name: "successful run", fail: "0"},
		{name: "failed donor publication", fail: "1"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input, output, indexes, syncDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			const date = "2023-01-02T03:04:05Z"
			inputs := []struct {
				name   string
				record gowarc.WarcRecord
			}{
				{"donor.warc", warctest.Response(t, "donor", date)},
				{"revisit.warc", warctest.Response(t, "revisit", date)},
				{"skip.warc", warctest.ResponseWithPayload(t, "skip", date, "distinct skipped payload")},
			}
			for _, entry := range inputs {
				if err := os.Rename(warctest.File(t, entry.record), filepath.Join(input, entry.name)); err != nil {
					t.Fatal(err)
				}
			}

			hook := testhook.Executable(t, "donor")
			t.Setenv("DEDUP_TEST_SYNC", syncDir)
			t.Setenv("DEDUP_TEST_FAIL", scenario.fail)
			runErr := runDedupCommand(t, input,
				"--one-to-one", "--concurrency", "3", "--continue-on-error", "--keep-index",
				"--output-dir", output, "--index-dir", indexes,
				"--open-input-file-hook", hook, "--open-output-file-hook", hook, "--close-output-file-hook", hook)
			if _, err := os.Stat(filepath.Join(syncDir, "revisit-published")); err != nil {
				t.Fatalf("revisit did not publish while the donor was waiting: %v, run error: %v", err, runErr)
			}

			digestIndex, indexErr := index.NewDigestIndex(indexes, true, false)
			if digestIndex != nil {
				defer testcheck.Close(t, digestIndex)
			}
			files, err := index.NewFileIndex(indexes, true, false)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, files)
			checkpointed, err := files.HasProcessedRecords()
			if err != nil {
				t.Fatal(err)
			}

			var report bytes.Buffer
			auditErr := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, output, "--verify-payloads")
			var result struct {
				Summary audit.Summary `json:"summary"`
			}
			if err := json.Unmarshal(report.Bytes(), &result); err != nil {
				t.Fatalf("audit: %v, %v\n%s", auditErr, err, report.String())
			}
			summary := result.Summary
			if scenario.fail == "1" {
				if runErr == nil || !strings.Contains(runErr.Error(), "donor publication failed") {
					t.Fatalf("run error = %v, want donor publication failure", runErr)
				}
				if indexErr == nil || !strings.Contains(indexErr.Error(), "unfinished dedup output") || checkpointed {
					t.Fatalf("index reopen error = %v, checkpoints written = %t", indexErr, checkpointed)
				}
				if auditErr == nil || summary.Files != 1 || summary.Revisits != 1 || summary.Missing != 1 {
					t.Fatalf("expected a dangling revisit in failed output: %v\n%s", auditErr, report.String())
				}
				return
			}
			if runErr != nil || indexErr != nil || !checkpointed {
				t.Fatalf("run error = %v, index reopen error = %v, checkpoints written = %t", runErr, indexErr, checkpointed)
			}
			if auditErr != nil || summary.Files != 2 || summary.Revisits != 1 || summary.Counts["output-consistent"] != 1 {
				t.Fatalf("expected a resolved cross-file revisit and no skipped output: %v\n%s", auditErr, report.String())
			}

			skipped := inputs[2].record
			key, err := getDigest(skipped)
			if err != nil || key == "" {
				t.Fatalf("invalid skip fixture: %q, %v", key, err)
			}
			ref, err := skipped.CreateRevisitRef(getRevisitProfile(skipped))
			if err != nil {
				t.Fatal(err)
			}
			if existing, err := digestIndex.ClaimDonor(key, ref); err != nil || existing != nil {
				t.Fatalf("skipped input claimed a donor: %v, %v", existing, err)
			}
		})
	}
}

func TestSharedWritersResolveConcurrentDonors(t *testing.T) {
	const date = "2023-01-02T03:04:05Z"
	first := warctest.File(t, warctest.Response(t, "first", date))
	second := warctest.File(t, warctest.Response(t, "second", date))
	output := t.TempDir()
	if err := runDedupCommand(t, first, second,
		"--concurrency", "2", "--concurrent-writers", "2", "--output-dir", output, "--index-dir", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	var report bytes.Buffer
	if err := cmdtest.Run(t, auditcmd.NewCmdAudit(), &report, output, "--verify-payloads"); err != nil {
		t.Fatalf("audit: %v\n%s", err, report.String())
	}
	var result struct {
		Summary audit.Summary `json:"summary"`
	}
	if err := json.Unmarshal(report.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Summary.Revisits != 1 || result.Summary.Counts["output-consistent"] != 1 {
		t.Fatalf("expected one resolved revisit: %s", report.String())
	}
}

func TestDedupRejectsUnparsedArchiveTail(t *testing.T) {
	const date = "2023-01-02T03:04:05Z"
	for _, scenario := range []struct {
		name string
		tail string
	}{
		{name: "extra line endings", tail: "\r\n"},
		{name: "incomplete next record", tail: "WARC"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input := warctest.File(t, warctest.Response(t, "first", date))
			data, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(input, append(data, scenario.tail...), 0o600); err != nil {
				t.Fatal(err)
			}
			output := t.TempDir()
			err = runDedupCommand(t, input, "--one-to-one", "--output-dir", output, "--index-dir", t.TempDir())
			if scenario.tail == "WARC" {
				if tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err); !ok || !tail.Final || tail.Stage != gowarc.WARCSignature {
					t.Fatalf("dedup error = %v, want incomplete final WARC signature", err)
				}
				entries, err := os.ReadDir(output)
				if err != nil || len(entries) != 0 {
					t.Fatalf("partial output = %v, %v", entries, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func runDedupCommand(t *testing.T, args ...string) error {
	t.Helper()
	viper.Reset()
	defer viper.Reset()
	cmd := NewCmdDedup()
	if err := viper.BindPFlags(cmd.Flags()); err != nil {
		t.Fatal(err)
	}
	return cmdtest.Run(t, cmd, io.Discard, args...)
}
