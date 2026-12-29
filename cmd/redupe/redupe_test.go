// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	archivefs "github.com/nationallibraryofnorway/warchaeology/v10/internal/fs"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testhook"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warctest"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/spf13/afero"
)

func TestMain(m *testing.M) {
	testhook.Main(m, runHook)
}

func runHook(mode string) error {
	switch mode {
	case "second-close":
		return testhook.FailSecondClose()
	case "block-file":
		return os.Mkdir(os.Getenv("WARC_FILE_NAME"), 0700)
	case "wait":
		if err := os.WriteFile(os.Getenv("TEST_HOOK_STARTED"), nil, 0600); err != nil {
			return err
		}
		time.Sleep(30 * time.Second)
		return errors.New("hook was not cancelled")
	}
	return fmt.Errorf("unexpected hook mode %q", mode)
}

func testOptions(t *testing.T, paths ...string) *RedupeOptions {
	t.Helper()
	out := t.TempDir()
	config, err := warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(out), warcwriterconfig.WithCompress(true), warcwriterconfig.WithConcurrentWriters(1))
	if err != nil {
		t.Fatal(err)
	}
	o := &RedupeOptions{
		Paths:           paths,
		OutputDir:       out,
		IndexDir:        t.TempDir(),
		Concurrency:     2,
		MinimumSizeGain: 0,
		Manifest:        true,
		FileWalker:      filewalker.New(filewalker.WithFs(afero.NewOsFs())),
		WriterConfig:    config,
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	})
	return o
}

func readManifest(t *testing.T, dir, y string) []manifestEntry {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, y, "manifest.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, f)
	var entries []manifestEntry
	decoder := jsontext.NewDecoder(f)
	for {
		var e manifestEntry
		err := json.UnmarshalDecode(decoder, &e)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	return entries
}

func TestThreeYearsIndependent(t *testing.T) {
	a := warctest.Response(t, "a", "2022-12-31T23:59:59Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	c := warctest.Revisit(t, "c", "2023-06-01T00:00:00Z", b)
	d := warctest.Revisit(t, "d", "2024-01-01T00:00:00Z", c)
	e := warctest.Response(t, "e", "2024-06-01T00:00:00Z")
	source1 := warctest.File(t, c, a, e)
	source2 := warctest.File(t, d, b)
	expected := map[string]string{"urn:uuid:a": "2022", "urn:uuid:b": "2023", "urn:uuid:c": "2023", "urn:uuid:d": "2024", "urn:uuid:e": "2024"}
	for _, concurrency := range []int{1, 4} {
		paths := []string{source1, source2}
		if concurrency == 4 {
			paths[0], paths[1] = paths[1], paths[0]
		}
		o := testOptions(t, paths...)
		o.Concurrency = concurrency
		o.VerifyPayloads = concurrency == 4
		if err := o.Run(t.Context()); err != nil {
			t.Fatalf("run: %v; report: %+v", err, o.report)
		}
		seen := map[string]string{}
		for _, y := range []string{"2022", "2023", "2024"} {
			if !o.report.Periods[y].Completed {
				t.Fatal("year not complete", y)
			}
			manifest := readManifest(t, o.OutputDir, y)
			donors := map[string]bool{}
			for _, m := range manifest {
				if seen[m.ID] != "" {
					t.Fatalf("duplicate output %s", m.ID)
				}
				seen[m.ID] = y
				if m.Action == "full" {
					donors[m.ID] = true
					continue
				}
				if m.Action != "revisit" || m.Target == nil || !donors[m.Target.TargetRecordId] {
					t.Fatal("not a direct in-year revisit", m)
				}
			}
			// Copy only this year to a separate location and verify using its own files.
			isolated := filepath.Join(t.TempDir(), y)
			if err := os.CopyFS(isolated, os.DirFS(filepath.Join(o.OutputDir, y))); err != nil {
				t.Fatal(err)
			}
			if _, err := readCompletion(isolated, o.report.Fingerprint); err != nil {
				t.Fatal(err)
			}
			// Capture-specific protocol headers must survive reconstruction.
			for _, m := range manifest {
				if m.Action != "full" {
					continue
				}
				f, err := os.Open(filepath.Join(isolated, m.Output.File))
				if err != nil {
					t.Fatal(err)
				}
				r, err := gowarc.NewReader(f, gowarc.ReaderConfig{Offset: m.Output.Offset})
				if err != nil {
					t.Fatal(err)
				}
				rec, err := r.Next()
				if err != nil {
					t.Fatal(err)
				}
				id := strings.TrimPrefix(m.ID, "urn:uuid:")
				if !bytes.Contains(rec.WarcRecord.Block().(gowarc.ProtocolHeaderBlock).ProtocolHeaderBytes(), []byte("X-Capture: "+id)) {
					t.Fatal("lost capture headers")
				}
				_ = rec.Close()
				_ = r.Close()
			}
		}
		if !reflect.DeepEqual(seen, expected) {
			t.Fatalf("wrong captures by period: %v", seen)
		}
	}
}

func TestBlockingFindings(t *testing.T) {
	cases := []struct {
		name    string
		records func(*testing.T) []gowarc.WarcRecord
		message string
	}{
		{"missing", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			return []gowarc.WarcRecord{warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)}
		}, "missing revisit target"},
		{"conflict", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			return []gowarc.WarcRecord{warctest.Response(t, "a", "2022-01-01T00:00:00Z"), warctest.Response(t, "a", "2022-02-01T00:00:00Z")}
		}, "conflicting record ID"},
		{"cycle", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
			b.WarcHeader().SetId(gowarc.WarcRefersTo, b.RecordId())
			return []gowarc.WarcRecord{b}
		}, "cycle"},
		{"profile", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
			b.WarcHeader().Set(gowarc.WarcProfile, gowarc.ProfileServerNotModifiedV1_1)
			return []gowarc.WarcRecord{a, b}
		}, "unsupported revisit profile"},
		{"segment", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			a.WarcHeader().Set(gowarc.WarcSegmentNumber, "1")
			return []gowarc.WarcRecord{a}
		}, "segmented"},
		{"digest", func(t *testing.T) []gowarc.WarcRecord {
			t.Helper()
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			a.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+strings.Repeat("0", 64))
			return []gowarc.WarcRecord{a}
		}, "digest mismatch"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			o := testOptions(t, warctest.File(t, tt.records(t)...))
			o.Audit = true
			o.VerifyPayloads = true
			if err := o.Run(t.Context()); err == nil {
				t.Fatal("expected failure")
			}
			data, _ := json.Marshal(o.report)
			if !strings.Contains(string(data), tt.message) {
				t.Fatalf("missing finding %s: %s", tt.message, data)
			}
			files, _ := os.ReadDir(o.OutputDir)
			if len(files) != 0 {
				t.Fatal("audit wrote output")
			}
		})
	}
}

func TestAliasesAndRestart(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	path := warctest.File(t, a, a)
	t.Chdir(filepath.Dir(path))
	o := testOptions(t, path, filepath.Base(path))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if o.report.Periods["2023"].Aliases != 1 {
		t.Fatal("duplicate was not an alias")
	}
	manifest := readManifest(t, o.OutputDir, "2023")
	if len(manifest) != 2 || manifest[0].Output != manifest[1].Output {
		t.Fatal("alias provenance missing", manifest)
	}
	fingerprint := o.report.Fingerprint
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	retry := testOptions(t, path)
	retry.OutputDir = o.OutputDir
	retry.IndexDir = o.IndexDir
	if err := retry.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if retry.report.Fingerprint != fingerprint {
		t.Fatal("inventory fingerprint unstable")
	}
	if err := retry.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\r\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	changed := testOptions(t, path)
	changed.OutputDir = o.OutputDir
	changed.IndexDir = o.IndexDir
	if err := changed.Run(t.Context()); err == nil {
		t.Fatal("changed source allowed on restart")
	}
	if _, err := readCompletion(filepath.Join(o.OutputDir, "2023"), fingerprint); err != nil {
		t.Fatal("completed year was damaged", err)
	}
}

func TestCancellation(t *testing.T) {
	o := testOptions(t, warctest.File(t, warctest.Response(t, "a", "2023-01-01T00:00:00Z")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := o.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !os.IsNotExist(err) {
		t.Fatal("cancelled year published")
	}
}

func TestMetadataAuditAndUTCYear(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:30:00+01:00")
	a.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+strings.Repeat("0", 64))
	source := warctest.File(t, a)
	o := testOptions(t, source)
	o.Audit = true
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if yr := o.report.Periods["2022"]; yr == nil || yr.Unchecked != 1 || yr.Verified != 0 {
		t.Fatal("audit/year accounting", o.report)
	}
	verified := testOptions(t, source)
	verified.Audit = true
	verified.VerifyPayloads = true
	if err := verified.Run(t.Context()); err == nil {
		t.Fatal("verification accepted invalid digest")
	}
}

func TestExactURIDateResolution(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
			b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
			b.WarcHeader().Delete(gowarc.WarcRefersTo)
			records := []gowarc.WarcRecord{b, a}
			if ambiguous {
				other := warctest.Response(t, "other", "2022-01-01T00:00:00Z")
				other.WarcHeader().Set(gowarc.WarcTargetURI, a.WarcHeader().Get(gowarc.WarcTargetURI))
				records = append(records, other)
			}
			o := testOptions(t, warctest.File(t, records...))
			err := o.Run(t.Context())
			if ambiguous && err == nil {
				t.Fatal("ambiguous URI/date accepted")
			}
			if !ambiguous && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetainContextRecordsAndResources(t *testing.T) {
	var records []gowarc.WarcRecord
	for i, typ := range []gowarc.RecordType{gowarc.Warcinfo, gowarc.Request, gowarc.Metadata, gowarc.Resource, gowarc.Resource} {
		b := gowarc.NewRecordBuilder(typ, gowarc.WithAddMissingDigest(true))
		b.AddWarcHeader(gowarc.WarcRecordID, fmt.Sprintf("<urn:uuid:context-%d>", i))
		b.AddWarcHeader(gowarc.WarcDate, "2023-01-01T00:00:00Z")
		b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/")
		b.AddWarcHeader(gowarc.ContentType, "application/octet-stream")
		if _, err := b.WriteString(warctest.Payload); err != nil {
			t.Fatal(err)
		}
		wr, _, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, wr)
		records = append(records, wr)
	}
	records[2].WarcHeader().SetId(gowarc.WarcConcurrentTo, "urn:uuid:outside")
	o := testOptions(t, warctest.File(t, records...))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries := readManifest(t, o.OutputDir, "2023")
	if len(entries) != 5 {
		t.Fatal("lost context records")
	}
	for _, e := range entries[:3] {
		if e.Action != "copy" {
			t.Fatal("context record deduplicated", e)
		}
	}
	if entries[3].Action != "full" || entries[4].Action != "revisit" {
		t.Fatal("resource deduplication", entries)
	}
	if len(o.report.Periods["2023"].Findings) == 0 {
		t.Fatal("missing contextual-reference finding")
	}
}

func TestOutputFailureAndResume(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	source := warctest.File(t, a, b)
	o := testOptions(t, source)
	t.Setenv("TEST_HOOK_DIR", t.TempDir())
	hook := testhook.Executable(t, "second-close")
	config, err := warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithCloseOutputFileHook(hook))
	if err != nil {
		t.Fatal(err)
	}
	preview := testOptions(t, source)
	preview.Audit, preview.VerifyPayloads = true, true
	preview.IndexDir = o.IndexDir
	preview.WriterConfig = config.ForDirectory(preview.OutputDir)
	if err := preview.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := preview.Close(); err != nil {
		t.Fatal(err)
	}
	o.WriterConfig = config
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("close failure ignored")
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2022", "completion.json")); err != nil {
		t.Fatal("completed year lost", err)
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !os.IsNotExist(err) {
		t.Fatal("failed year published")
	}
	staging, err := filepath.Glob(filepath.Join(o.OutputDir, ".redupe-*"))
	if err != nil || len(staging) != 0 {
		t.Fatal("staging leaked", staging, err)
	}
	fingerprint := o.report.Fingerprint
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	retry := testOptions(t, source)
	retry.OutputDir = o.OutputDir
	retry.IndexDir = o.IndexDir
	retry.WriterConfig, err = warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithCloseOutputFileHook(hook))
	if err != nil {
		t.Fatal(err)
	}
	if err := retry.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := readCompletion(filepath.Join(o.OutputDir, "2022"), fingerprint); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveInputAndCrossFileAliases(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	source := warctest.File(t, a)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "inputs.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for _, name := range []string{"one/input.warc", "two/input.warc"} {
		member, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(z.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	o := testOptions(t, path)
	o.FileWalker.Recursive = true
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if o.report.Periods["2023"].Aliases != 1 {
		t.Fatal("archive members not cataloged separately")
	}
	mounted, err := archivefs.ResolveFilesystem(afero.NewOsFs(), path)
	if err != nil {
		t.Fatal(err)
	}
	fromRoot := testOptions(t, "/")
	fromRoot.FileWalker = filewalker.New(filewalker.WithFs(mounted))
	fromRoot.FileWalker.SourceRoot = path
	if err := fromRoot.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fromRoot.report.Periods["2023"].Aliases != 1 {
		t.Fatal("mounted archive root did not include both members")
	}
}

func TestCrossFileConflictsAndInvalidDates(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	b := warctest.Response(t, "a", "2023-02-01T00:00:00Z")
	o := testOptions(t, warctest.File(t, a), warctest.File(t, b))
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("cross-file conflict accepted")
	}
	a.WarcHeader().Set(gowarc.WarcDate, "invalid")
	invalid := testOptions(t, warctest.File(t, a))
	invalid.Audit = true
	if err := invalid.Run(t.Context()); err == nil {
		t.Fatal("invalid date accepted")
	}
}

func TestMissingAndDifferentlyEncodedDigests(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	b := warctest.Response(t, "b", "2023-02-01T00:00:00Z")
	a.WarcHeader().Delete(gowarc.WarcPayloadDigest)
	sum := sha1.Sum([]byte(warctest.Payload))
	b.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha1:"+base32.StdEncoding.EncodeToString(sum[:]))
	o := testOptions(t, warctest.File(t, b, a))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	manifest := readManifest(t, o.OutputDir, "2023")
	if manifest[0].Action != "full" || manifest[1].Action != "revisit" {
		t.Fatal("digest metadata affected identity", manifest)
	}
}

func TestWriteFailureDoesNotPublish(t *testing.T) {
	o := testOptions(t, warctest.File(t, warctest.Response(t, "a", "2023-01-01T00:00:00Z")))
	hook := testhook.Executable(t, "block-file")
	var err error
	o.WriterConfig, err = warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithOpenOutputFileHook(hook))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("writer failure ignored")
	}
	entries, err := os.ReadDir(o.OutputDir)
	if err != nil || len(entries) != 0 {
		t.Fatal("failed output left behind", entries, err)
	}
}

func TestMinimumGainAndConfigurationChange(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	b := warctest.Response(t, "b", "2023-02-01T00:00:00Z")
	source := warctest.File(t, a, b)
	o := testOptions(t, source)
	o.MinimumSizeGain = bytesize.Size(len(warctest.Payload))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if o.report.Configuration.MinimumSizeGain != o.MinimumSizeGain || o.report.Periods["2023"].Revisits != 0 {
		t.Fatal("minimum gain ignored")
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	changed := testOptions(t, source)
	changed.IndexDir = o.IndexDir
	changed.OutputDir = o.OutputDir
	if err := changed.Run(t.Context()); err == nil {
		t.Fatal("changed effective configuration allowed")
	}
}

func TestReconstructionOwnershipAnd304(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	rebuilt, err := loader.ReconstructIdentical(b, a)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, rebuilt)
	if err := errors.Join(a.Close(), b.Close()); err != nil {
		t.Fatal(err)
	}
	if err := inventory.VerifyRecord(rebuilt); err != nil {
		t.Fatal("reconstruction borrowed input resources", err)
	}
	reader, err := inventory.PayloadReader(rebuilt)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != warctest.Payload {
		t.Fatal("reconstruction lost payload", err)
	}
	donor := warctest.Response(t, "other", "2022-01-01T00:00:00Z")
	bad := gowarc.NewRecordBuilder(gowarc.Revisit)
	bad.AddWarcHeader(gowarc.WarcRecordID, "<urn:uuid:bad>")
	bad.AddWarcHeader(gowarc.WarcDate, "2023-01-01T00:00:00Z")
	bad.AddWarcHeader(gowarc.WarcProfile, gowarc.ProfileIdenticalPayloadDigestV1_1)
	bad.AddWarcHeader(gowarc.WarcPayloadDigest, donor.WarcHeader().Get(gowarc.WarcPayloadDigest))
	if _, err := bad.WriteString("HTTP/1.1 304 Not Modified\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	rec, _, err := bad.Build()
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, rec)
	if _, err := loader.ReconstructIdentical(rec, donor); err == nil {
		t.Fatal("attached payload to 304 headers")
	}
}

func TestChainDepthAndNoClosestFallback(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	records := []gowarc.WarcRecord{a}
	for i := 1; i < 34; i++ {
		records = append(records, warctest.Revisit(t, fmt.Sprint(i), fmt.Sprintf("2023-01-01T00:00:%02dZ", i), records[len(records)-1]))
	}
	o := testOptions(t, warctest.File(t, records...))
	o.Audit = true
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("excessive chain accepted")
	}
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	b.WarcHeader().Delete(gowarc.WarcRefersTo)
	b.WarcHeader().Set(gowarc.WarcRefersToDate, "2022-01-01T00:00:01Z")
	exact := testOptions(t, warctest.File(t, a, b))
	exact.Audit = true
	if err := exact.Run(t.Context()); err == nil {
		t.Fatal("nearest capture used as donor")
	}
}

func TestCancellationDuringOutputHook(t *testing.T) {
	o := testOptions(t, warctest.File(t, warctest.Response(t, "a", "2023-01-01T00:00:00Z")))
	marker := filepath.Join(t.TempDir(), "started")
	t.Setenv("TEST_HOOK_STARTED", marker)
	hook := testhook.Executable(t, "wait")
	var err error
	o.WriterConfig, err = warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithOpenOutputFileHook(hook))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- o.Run(ctx) }()
	startErr := testhook.WaitFor(ctx, marker)
	started := time.Now()
	cancel()
	err = <-done
	if startErr != nil {
		t.Fatalf("hook failed to start: %v (run: %v)", startErr, err)
	}
	if err == nil {
		t.Fatal("cancelled output succeeded")
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("output hook ignored cancellation")
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !os.IsNotExist(err) {
		t.Fatal("cancelled output published")
	}
}

func TestIntervals(t *testing.T) {
	for _, tc := range []struct {
		interval string
		periods  []string
	}{
		{"year", []string{"2024"}},
		{"month", []string{"2024-02", "2024-03"}},
		{"day", []string{"2024-02-29", "2024-03-01", "2024-03-02"}},
		{"P3M", []string{"2023-12", "2024-03"}},
	} {
		t.Run(tc.interval, func(t *testing.T) {
			a := warctest.Response(t, "a", "2024-03-01T00:30:00+01:00")
			b := warctest.Revisit(t, "b", "2024-03-01T00:00:00Z", a)
			c := warctest.Revisit(t, "c", "2024-03-01T12:00:00Z", b)
			d := warctest.Revisit(t, "d", "2024-03-02T00:00:00Z", c)
			source := warctest.File(t, d, b, a, c)
			o := testOptions(t, source)
			o.Interval = tc.interval
			if tc.interval == "P3M" {
				o.Anchor = "2024-03-01"
			}
			if err := o.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(o.report.Periods) != len(tc.periods) {
				t.Fatalf("periods: %v", o.report.Periods)
			}
			for _, period := range tc.periods {
				report := o.report.Periods[period]
				if report == nil || !report.Completed {
					t.Fatalf("incomplete period %s", period)
				}
				entries := readManifest(t, o.OutputDir, period)
				if entries[0].Action != "full" {
					t.Fatal("period must start with full payload")
				}
				for _, entry := range entries[1:] {
					if entry.Action != "revisit" || entry.Target.TargetRecordId != entries[0].ID {
						t.Fatal("revisit must target this period's donor")
					}
				}
				isolated := filepath.Join(t.TempDir(), period)
				if err := os.CopyFS(isolated, os.DirFS(filepath.Join(o.OutputDir, period))); err != nil {
					t.Fatal(err)
				}
				if _, err := readCompletion(isolated, o.report.Fingerprint); err != nil {
					t.Fatal(err)
				}
			}
			if err := o.Close(); err != nil {
				t.Fatal(err)
			}
			changed := testOptions(t, source)
			changed.IndexDir, changed.OutputDir = o.IndexDir, o.OutputDir
			changed.Interval = "day"
			if tc.interval == "day" {
				changed.Interval = "month"
			}
			if err := changed.Run(t.Context()); err == nil {
				t.Fatal("changed interval allowed restart")
			}
		})
	}
}

func TestInvalidInterval(t *testing.T) {
	o := testOptions(t, "unused.warc")
	o.Interval = "week"
	if err := o.Validate(); err == nil {
		t.Fatal("invalid interval accepted")
	}
}

func TestRecoverRecordedInventory(t *testing.T) {
	o := testOptions(t)
	o.Audit = true
	if err := o.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	old := o.workDir
	unrelated := filepath.Join(o.IndexDir, "inventory-user")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	// Release the handles as a terminated process would, preserving the ledger.
	o.workDir = ""
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	interrupted := testOptions(t, "unused.warc")
	interrupted.IndexDir = o.IndexDir
	if err := interrupted.open(t.Context()); err != nil {
		t.Fatalf("interrupted scratch could not be restarted: %v", err)
	}
	if err := interrupted.Close(); err != nil {
		t.Fatal(err)
	}
	retry := testOptions(t)
	retry.Audit = true
	retry.IndexDir = o.IndexDir
	if err := retry.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale inventory: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal(err)
	}
}

func TestRejectSwappedCompletion(t *testing.T) {
	for _, period := range []string{"2023", "2023-02", "2023-02-01"} {
		dir := filepath.Join(t.TempDir(), period)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		c := completion{Report: Report{Fingerprint: "same"}, Period: "2024", Checksums: map[string]string{}}
		if err := writeJSON(filepath.Join(dir, "completion.json"), c); err != nil {
			t.Fatal(err)
		}
		if _, err := readCompletion(dir, "same"); err == nil {
			t.Fatalf("accepted swapped %s", period)
		}
	}
}

func resource(t *testing.T, id, date string) gowarc.WarcRecord {
	t.Helper()
	b := gowarc.NewRecordBuilder(gowarc.Resource, gowarc.WithAddMissingDigest(true))
	b.AddWarcHeader(gowarc.WarcRecordID, "<urn:uuid:"+id+">")
	b.AddWarcHeader(gowarc.WarcDate, date)
	b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/"+id)
	b.AddWarcHeader(gowarc.ContentType, "application/octet-stream")
	if _, err := b.WriteString(warctest.Payload); err != nil {
		t.Fatal(err)
	}
	wr, _, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wr.Close() })
	return wr
}

func TestContradictoryRevisitBlocksPublication(t *testing.T) {
	for _, tc := range []struct{ header, value, finding string }{
		{gowarc.WarcPayloadDigest, "sha256:" + strings.Repeat("0", 64), "digest mismatch"},
		{gowarc.WarcRefersToTargetURI, "https://other.example/", "conflicting target URI or date"},
		{gowarc.WarcRefersToDate, "invalid", "invalid revisit target date"},
		{gowarc.WarcRefersToDate, "2020-01-01T00:00:00Z", "conflicting target URI or date"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			a := resource(t, "a", "2023-01-01T00:00:00Z")
			original := resource(t, "b", "2023-02-01T00:00:00Z")
			b, err := original.ToRevisitRecord(&gowarc.RevisitRef{
				Profile:        gowarc.ProfileIdenticalPayloadDigestV1_1,
				TargetRecordId: a.RecordId(),
				TargetUri:      a.WarcHeader().Get(gowarc.WarcTargetURI),
				TargetDate:     a.WarcHeader().Get(gowarc.WarcDate),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, b)
			b.WarcHeader().Delete(gowarc.WarcPayloadDigest)
			b.WarcHeader().Set(tc.header, tc.value)
			o := testOptions(t, warctest.File(t, a, b))
			if err := o.Run(t.Context()); err == nil {
				t.Fatal("contradictory revisit accepted")
			}
			period := o.report.Periods["2023"]
			if period == nil || period.Completed || period.Failed != 1 || len(period.Findings) != 1 || !strings.Contains(period.Findings[0].Message, tc.finding) {
				t.Fatalf("unexpected period report: %+v", period)
			}
			if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected publication: %v", err)
			}
		})
	}
}

func TestTruncatedCaptureCannotDonate(t *testing.T) {
	a := resource(t, "partial", "2023-01-01T00:00:00Z")
	a.WarcHeader().Set(gowarc.WarcTruncated, "length")
	b := resource(t, "complete", "2023-02-01T00:00:00Z")
	c := resource(t, "later", "2023-03-01T00:00:00Z")
	o := testOptions(t, warctest.File(t, a, b, c))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	m := readManifest(t, o.OutputDir, "2023")
	if len(m) != 3 || m[0].Action != actionFull || m[1].Action != actionFull || m[2].Target == nil || m[2].Target.TargetRecordId != b.RecordId() {
		t.Fatalf("unexpected donor selection: %+v", m)
	}
}

func TestInventoryAcceptsTrailingLineEndings(t *testing.T) {
	source := warctest.File(t, warctest.Response(t, "a", "2023-01-01T00:00:00Z"))
	f, err := os.OpenFile(source, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\r\n")
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	o := testOptions(t, source)
	o.Audit = true
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteSourceCannotPublish(t *testing.T) {
	data, err := os.ReadFile("../../testdata/warc/single-record.warc")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "partial.warc")
	if err := os.WriteFile(source, append(data, "WARC/1.1"...), 0600); err != nil {
		t.Fatal(err)
	}
	o := testOptions(t, source)
	err = o.Run(t.Context())
	if tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err); !ok || !tail.Final || tail.Stage != gowarc.RecordVersion {
		t.Fatalf("inventory error %v", err)
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published incomplete period: %v", err)
	}
}

func TestReportCannotModifyPublishedPeriod(t *testing.T) {
	o := testOptions(t, warctest.File(t, resource(t, "source", "2023-01-01T00:00:00Z")))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	period := filepath.Join(o.OutputDir, "2023")
	before, err := directoryChecksums(period)
	if err != nil {
		t.Fatal(err)
	}
	o.ReportPath = filepath.Join(period, "manifest.jsonl")
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("accepted report inside period")
	}
	after, err := directoryChecksums(period)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("period changed: %v", err)
	}
}

func TestReportPathAliases(t *testing.T) {
	o := testOptions(t, warctest.File(t, resource(t, "source", "2023-01-01T00:00:00Z")))
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	period := filepath.Join(o.OutputDir, "2023")
	marker := filepath.Join(period, "manifest.jsonl")
	alias := filepath.Join(t.TempDir(), "period")
	if err := os.Symlink(period, alias); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	o.ReportPath = filepath.Join(alias, "elsewhere.json")
	if err := o.checkReportPaths(t.Context()); err == nil {
		t.Fatal("allowed report through symlink to period")
	}
	o.ReportPath = filepath.Join(o.OutputDir, "report.json")
	findings := o.ReportPath + ".findings.jsonl"
	if err := os.Link(marker, findings); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	before, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	f, err := createFindings(findings)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(marker)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("findings truncated published manifest")
	}
}

func TestOlderLedgerRequiresFreshPreview(t *testing.T) {
	o := testOptions(t, "unused.warc")
	if err := o.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := o.state.Update(func(tx *badger.Txn) error { return tx.Set([]byte("!format"), []byte("redupe-ledger-v2")) }); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	retry := testOptions(t, "unused.warc")
	retry.IndexDir = o.IndexDir
	if err := retry.open(t.Context()); err == nil || !strings.Contains(err.Error(), "new index directory") {
		t.Fatal(err)
	}
}

func TestResourceRevisitUsesCaptureFraming(t *testing.T) {
	const entity = "hello"
	const httpBlock = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nX-Capture: two\r\n\r\n5\r\nhello\r\n0\r\n\r\n"
	plain := warctest.Resource(t, "one", "text/plain", entity)
	framed := warctest.Resource(t, "two", "application/http; msgtype=response", httpBlock)
	for _, tc := range []struct {
		donor, capture gowarc.WarcRecord
		want           string
	}{{plain, framed, httpBlock}, {framed, plain, entity}} {
		ref, err := tc.donor.CreateRevisitRef(gowarc.ProfileIdenticalPayloadDigestV1_1)
		if err != nil {
			t.Fatal(err)
		}
		link, err := tc.capture.ToRevisitRecord(ref)
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, link)
		got, err := loader.ReconstructIdentical(link, tc.donor)
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, got)
		raw, err := got.Block().RawBytes()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(raw)
		if err != nil || string(data) != tc.want {
			t.Fatalf("reconstructed block %q, error %v", data, err)
		}
		if err := inventory.VerifyRecord(got); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStagedPayloadVerificationIsOptIn(t *testing.T) {
	donor := warctest.ResponseWithPayload(t, "a", "2023-01-01T00:00:00Z", "original body")
	o := testOptions(t, warctest.File(t, donor))
	o.Manifest = false
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	o.report.Periods = make(map[string]*PeriodReport)
	if err := o.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	config, err := warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithCompress(false))
	if err != nil {
		t.Fatal(err)
	}
	o.WriterConfig = config
	run := &stream{RedupeOptions: o, stages: make(map[string]*periodOutput)}
	defer func() {
		if err := run.cleanup(); err != nil {
			t.Error(err)
		}
	}()
	if err := run.scanInputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	stage := run.stages["2023"]
	if err := stage.close(); err != nil {
		t.Fatal(err)
	}
	dir := stage.dir
	paths, err := filepath.Glob(filepath.Join(dir, "*.warc"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("staged WARCs: %v, %v", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil || !bytes.Contains(raw, []byte("original body")) {
		t.Fatal("missing staged body", err)
	}
	if err := os.WriteFile(paths[0], bytes.Replace(raw, []byte("original body"), []byte("modified body"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := o.verifyPeriod(t.Context(), dir, 1); err != nil {
		t.Fatalf("structural verification: %v", err)
	}
	o.VerifyPayloads = true
	if _, err := o.verifyPeriod(t.Context(), dir, 1); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("full verification accepted modified body: %v", err)
	}
}

func TestStreamingForwardReferences(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	c := warctest.Revisit(t, "c", "2023-01-02T00:00:00Z", b)
	d := warctest.Response(t, "d", "2023-01-03T00:00:00Z")
	for _, files := range [][]string{{warctest.File(t, c, b, d, a)}, {warctest.File(t, c, b), warctest.File(t, d, a)}} {
		o := testOptions(t, files...)
		o.Concurrency = 1
		o.VerifyPayloads = true
		if err := o.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		yr := o.report.Periods["2023"]
		if yr.Deferred != 2 || yr.Selected != 3 || yr.Verified != 3 || yr.Revisits != 2 || yr.Failed != 0 {
			t.Fatalf("forward references: %+v", yr)
		}
		rows := readManifest(t, o.OutputDir, "2023")
		if len(rows) != 3 || rows[0].ID != d.RecordId() || rows[1].Target.TargetRecordId != d.RecordId() || rows[2].Target.TargetRecordId != d.RecordId() {
			t.Fatalf("wrong donor: %+v", rows)
		}
	}
}

func TestStreamingMissingDonor(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	d := warctest.Response(t, "d", "2024-01-01T00:00:00Z")
	o := testOptions(t, warctest.File(t, b, d))
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("missing donor accepted")
	}
	yr := o.report.Periods["2023"]
	if yr.Deferred != 1 || yr.Failed != 1 || yr.Completed || len(yr.Findings) != 1 || !strings.Contains(yr.Findings[0].Message, a.RecordId()) || !strings.Contains(yr.Findings[0].Message, b.RecordId()) {
		t.Fatalf("missing diagnostics: %+v", yr)
	}
	if _, err := os.Stat(filepath.Join(o.OutputDir, "2023")); !os.IsNotExist(err) {
		t.Fatalf("published broken year: %v", err)
	}
	if _, err := readCompletion(filepath.Join(o.OutputDir, "2024"), o.report.Fingerprint); err != nil {
		t.Fatal(err)
	}
}

func TestLateConflictInvalidatesStagedChains(t *testing.T) {
	a := warctest.Response(t, "a", "2022-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", a)
	c := warctest.Revisit(t, "c", "2024-01-01T00:00:00Z", b)
	conflict := warctest.ResponseWithPayload(t, "a", "2022-01-01T00:00:00Z", "different")
	o := testOptions(t, warctest.File(t, a, b, c, conflict))
	if err := o.Run(t.Context()); err == nil {
		t.Fatal("late conflict ignored")
	}
	for _, year := range []string{"2022", "2023", "2024"} {
		if r := o.report.Periods[year]; r.Completed || r.Failed == 0 {
			t.Fatalf("conflict did not block %s: %+v", year, r)
		}
	}
	if files, err := os.ReadDir(o.OutputDir); err != nil || len(files) != 0 {
		t.Fatalf("published ambiguous records: %v %v", files, err)
	}
}

func TestReopenEvictedPeriod(t *testing.T) {
	var records []gowarc.WarcRecord
	for i := 1; i <= 7; i++ {
		records = append(records, warctest.Response(t, fmt.Sprint(i), fmt.Sprintf("2024-03-%02dT00:00:00Z", i)))
	}
	records = append(records, warctest.Response(t, "again", "2024-03-01T01:00:00Z"))
	o := testOptions(t, warctest.File(t, records...))
	o.Interval = "day"
	o.VerifyPayloads = true
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := readManifest(t, o.OutputDir, "2024-03-01")
	if len(rows) != 2 || rows[0].Output.File == rows[1].Output.File || rows[1].Target.TargetRecordId != rows[0].ID {
		t.Fatalf("lost donor or manifest after reopening: %+v", rows)
	}
}

func TestIdentityDeferredRevisit(t *testing.T) {
	a := warctest.Response(t, "a", "2023-01-01T00:00:00Z")
	b := warctest.Revisit(t, "b", "2023-01-02T00:00:00Z", a)
	d := warctest.ResponseWithPayload(t, "d", "2023-01-03T00:00:00Z", "other")
	first := warctest.File(t, d, b)
	later := filepath.Join(filepath.Dir(first), "z.warc")
	if err := os.Rename(warctest.File(t, a), later); err != nil {
		t.Fatal(err)
	}
	o := testOptions(t, first, later)
	o.Concurrency = 1
	o.VerifyPayloads = true
	config, err := warcwriterconfig.New("redupe", warcwriterconfig.WithOutDir(o.OutputDir), warcwriterconfig.WithOneToOneWriter(true), warcwriterconfig.WithCompress(true))
	if err != nil {
		t.Fatal(err)
	}
	o.WriterConfig = config
	if err := o.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := readManifest(t, o.OutputDir, "2023")
	if len(rows) != 3 || rows[0].ID != d.RecordId() || rows[1].Output.File != "z.warc.gz" || rows[2].ID != b.RecordId() || rows[2].Target == nil || rows[2].Target.TargetRecordId != a.RecordId() {
		t.Fatalf("unexpected manifest: %+v", rows)
	}
	loc := rows[2].Output
	if loc.File != filepath.Base(first)+".gz" || loc.Offset <= rows[0].Output.Offset {
		t.Fatalf("wrong deferred location: %+v", loc)
	}
	reader, err := gowarc.Open(filepath.Join(o.OutputDir, "2023", loc.File), gowarc.ReaderConfig{Offset: loc.Offset})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	rec, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, rec)
	if rec.WarcRecord.RecordId() != b.RecordId() {
		t.Fatal("manifest offset points to wrong record")
	}
}

func TestBracketedWARC10Donor(t *testing.T) {
	for _, kind := range []gowarc.RecordType{gowarc.Resource, gowarc.Response} {
		t.Run(kind.String(), func(t *testing.T) {
			var input []gowarc.WarcRecord
			for _, id := range []string{"a", "b"} {
				var wr gowarc.WarcRecord
				if kind == gowarc.Resource {
					wr = warctest.Resource(t, id, "text/plain", warctest.Payload)
				} else {
					wr = warctest.Response(t, id, "2022-01-01T00:00:00Z")
				}
				wr.WarcHeader().Set(gowarc.WarcTargetURI, "<https://example.org/"+id+">")
				input = append(input, wr)
			}
			path := warctest.File(t, input...)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("WARC/1.1\r\n"), []byte("WARC/1.0\r\n")), 0600); err != nil {
				t.Fatal(err)
			}
			o := testOptions(t, path)
			o.VerifyPayloads = true
			if err := o.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			rows := readManifest(t, o.OutputDir, "2022")
			if len(rows) != 2 || rows[1].Action != actionRevisit || rows[1].Target == nil || rows[1].Target.TargetUri != "https://example.org/a" {
				t.Fatalf("unexpected manifest %+v", rows)
			}
			for j, row := range rows {
				r, err := gowarc.Open(filepath.Join(o.OutputDir, "2022", row.Output.File), gowarc.ReaderConfig{Offset: row.Output.Offset})
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, r)
				rec, err := r.Next()
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, rec)
				if rec.WarcRecord.WarcHeader().Get(gowarc.WarcTargetURI) != input[j].WarcHeader().Get(gowarc.WarcTargetURI) {
					t.Fatal("rewrote WARC-Target-URI")
				}
			}
		})
	}
}

func TestExactURIDateDigestEvidence(t *testing.T) {
	const date = "2022-01-01T00:00:00Z"
	for _, tc := range []struct {
		name                         string
		audit, verify, missing, fail bool
	}{
		{"header preview", true, false, false, true},
		{"verified preview", true, true, false, false},
		{"rewrite", false, false, false, false},
		{"verified rewrite", false, true, false, false},
		{"no matching digest", false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			donor := warctest.Response(t, "a", date)
			other := warctest.ResponseWithPayload(t, "other", date, "unrelated")
			other.WarcHeader().Set(gowarc.WarcTargetURI, donor.WarcHeader().Get(gowarc.WarcTargetURI))
			revisit := warctest.Revisit(t, "b", "2023-01-01T00:00:00Z", donor)
			revisit.WarcHeader().Delete(gowarc.WarcRefersTo)
			if tc.missing {
				revisit.WarcHeader().Set(gowarc.WarcPayloadDigest, "sha256:"+strings.Repeat("0", 64))
			}
			chain := warctest.Revisit(t, "c", "2024-01-01T00:00:00Z", revisit)
			o := testOptions(t, warctest.File(t, chain, revisit), warctest.File(t, other), warctest.File(t, donor))
			o.Audit, o.VerifyPayloads = tc.audit, tc.verify
			err := o.Run(t.Context())
			if tc.fail {
				if err == nil || o.report.Periods["2023"].Failed != 1 || !strings.Contains(o.report.Periods["2023"].Findings[0].Message, "ambiguous revisit target") {
					t.Fatalf("expected ambiguity: %v %+v", err, o.report.Periods)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, period := range []string{"2023", "2024"} {
				if p := o.report.Periods[period]; p.Verified != 1 || p.Full != 1 || p.Deferred != 1 {
					t.Fatalf("unexpected %s: %+v", period, p)
				}
				if !o.Audit {
					rows := readManifest(t, o.OutputDir, period)
					if len(rows) != 1 || rows[0].Action != actionFull {
						t.Fatalf("unexpected %s: %+v", period, rows)
					}
				}
			}
		})
	}
}
