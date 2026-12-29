// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/redupe"
	"github.com/nationallibraryofnorway/warchaeology/v10/cmd/validate"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/fulltext"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/server/archiveapi"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/server/coreserver"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testhook"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/zipnum"
	"github.com/spf13/afero"
	"github.com/spf13/viper"
)

func TestMain(m *testing.M) {
	testhook.Main(m, runHook)
}

func runHook(mode string) error {
	switch mode {
	case "skip":
		os.Exit(10)
	case "reject":
		return errors.New(hookRejection)
	case "reject-bad":
		if filepath.Base(os.Getenv("WARC_SRC_FILE_NAME")) == "bad.warc" {
			return errors.New(hookRejection)
		}
		return nil
	case "second-close":
		return testhook.FailSecondClose()
	case "log-output":
		kind := os.Getenv("WARC_HOOK_TYPE")
		if kind == "CloseOutputFile" {
			info, err := os.Stat(os.Getenv("WARC_FILE_NAME"))
			if err != nil {
				return err
			}
			if os.Getenv("WARC_INFO_ID") == "" || os.Getenv("WARC_SIZE") != fmt.Sprint(info.Size()) {
				return errors.New("invalid close hook metadata")
			}
		}
		f, err := os.OpenFile(os.Getenv("HOOK_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(f, kind, os.Getenv("WARC_SRC_FILE_NAME"))
		return errors.Join(err, f.Close())
	}
	return fmt.Errorf("unexpected hook mode %q", mode)
}

func TestZipnumSubcommands(t *testing.T) {
	t.Cleanup(viper.Reset)
	dir := t.TempDir()
	input := filepath.Join(dir, "part,2.cdxj")
	if err := os.WriteFile(input, []byte("com,example)/ 20200101000000 {\"url\":\"https://example.com/\",\"filename\":\"a.warc.gz\",\"offset\":\"0\",\"length\":\"100\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing*.cdxj")
	unpublished := filepath.Join(dir, "unpublished")
	if err := executeCaptureCommand(t, "zipnum", "build", input, missing, "--output-dir", unpublished); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("unmatched glob: %v", err)
	}
	if _, err := os.Stat(unpublished); !os.IsNotExist(err) {
		t.Fatalf("partial cluster: %v", err)
	}
	first, added := filepath.Join(dir, "first"), filepath.Join(dir, "added")
	merged, repartitioned := filepath.Join(dir, "merged"), filepath.Join(dir, "repartitioned")
	for _, tt := range []struct {
		args   []string
		output string
		count  int
	}{
		{[]string{"build", input, "--lines", "1", "--blocks", "1"}, first, 1},
		{[]string{"add", first, input}, added, 2},
		{[]string{"merge", first, added}, merged, 3},
		{[]string{"repartition", merged, "--lines", "2", "--blocks", "2"}, repartitioned, 3},
	} {
		viper.Reset()
		app := newTestApplication()
		app.Root.SetOut(io.Discard)
		app.Root.SetErr(io.Discard)
		args := append([]string{"zipnum"}, tt.args...)
		app.Root.SetArgs(append(args, "--output-dir", tt.output))
		if err := app.Execute(); err != nil {
			t.Fatal(err)
		}
		reader, err := zipnum.Open(tt.output)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		err = reader.Scan(context.Background(), "", "", func(*cdx.Capture) error { count++; return nil })
		closeErr := reader.Close()
		if err != nil || closeErr != nil || count != tt.count {
			t.Fatalf("%s: captures=%d want=%d, scan=%v close=%v", tt.args[0], count, tt.count, err, closeErr)
		}
	}
}

func TestCaptureCommandValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"readonly inputs", []string{"serve", "--read-only", "capture.warc"}, nil, "rejects ingestion"},
		{"zipnum skips overflow", []string{"serve", "--index-format=zipnum", "--skip-overflow-scans"}, nil, "requires a Badger catalogue"},
		{"direct skips overflow", []string{"serve", "--wacz-index=direct", "a.wacz"}, map[string]string{"WARC_SKIP_OVERFLOW_SCANS": "true"}, "requires a Badger catalogue"},
		{"zipnum inputs", []string{"serve", "--index-format", "zipnum", "capture.warc"}, nil, "does not accept ingestion"},
		{"zipnum database flag", []string{"serve", "--index-format", "zipnum", "--index-dir", "db"}, nil, "index-dir is not valid"},
		{"zipnum database environment", []string{"serve", "--index-format", "zipnum"}, map[string]string{"WARC_INDEX_DIR": "db"}, "index-dir is not valid"},
		{"badger export filename", []string{"index", "--index-format", "badger", "--index-file", "-"}, nil, "index-file requires"},
		{"file export database directory", []string{"index", "capture.warc"}, map[string]string{"WARC_INDEX_DIR": "db"}, "index-dir requires"},
		{"serve export filename", []string{"serve", "--index-file", "captures.cdxj"}, nil, "index-file is not valid"},
		{"old export flag", []string{"index", "--index-out", "captures.cdxj"}, nil, "unknown flag: --index-out"},
		{"old database flag", []string{"index", "--badger-dir", "db"}, nil, "unknown flag: --badger-dir"},
		{"zipnum layout environment", []string{"zipnum", "build", "missing.cdxj"}, map[string]string{"WARC_LINES": "0"}, "line and block counts must be positive"},
		{"zipnum merge inputs", []string{"zipnum", "merge", "missing"}, nil, "accepts 2 arg(s)"},
		{"zipnum add inputs", []string{"zipnum", "add", "missing"}, nil, "accepts 2 arg(s)"},
		{"zipnum repartition inputs", []string{"zipnum", "repartition", "one", "two"}, nil, "accepts 1 arg(s)"},
		{"direct needs path", []string{"serve", "--wacz-index", "direct"}, nil, "exactly one local"},
		{"direct needs one package", []string{"serve", "--wacz-index", "direct", "a.wacz", "b.wacz"}, nil, "exactly one local"},
		{"direct rejects index format", []string{"serve", "--wacz-index", "direct", "--index-format", "badger", "a.wacz"}, nil, "index-format is not valid"},
		{"direct rejects database directory", []string{"serve", "--wacz-index", "direct", "a.wacz"}, map[string]string{"WARC_INDEX_DIR": "db"}, "index-dir is not valid"},
		{"direct rejects ingestion", []string{"serve", "--wacz-index", "direct", "--post-append", "a.wacz"}, nil, "post-append is not valid"},
		{"direct is a serving mode", []string{"index", "--wacz-index", "direct", "a.wacz"}, nil, "auto or warc"},
		{"invalid prefix", []string{"serve", "--path-prefix", "invalid"}, nil, "path-prefix must start"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			app := newTestApplication()
			app.Root.SetOut(io.Discard)
			app.Root.SetErr(io.Discard)
			app.Root.SetArgs(tt.args)
			if err := app.Execute(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func openCommandCheckpoints(t *testing.T, command, dir string) *index.FileIndex {
	t.Helper()
	if command == "validate" {
		flags := validate.NewValidateFlags()
		options, err := flags.ToOptions()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { testcheck.Close(t, options) })
		return options.FileIndex
	}
	files, err := index.NewFileIndex(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testcheck.Close(t, files) })
	return files
}

func executeCaptureCommand(t *testing.T, args ...string) error {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	app := newTestApplication()
	app.Root.SetOut(io.Discard)
	app.Root.SetErr(io.Discard)
	app.Root.SetArgs(args)
	return app.Execute()
}

func TestArchiveOutputsRejectInputAliases(t *testing.T) {
	warc, err := os.ReadFile("../testdata/warc/single-record.warc")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index direct", "index directory", "index source list", "redupe archive", "redupe findings", "redupe explicit mount"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source.warc")
			if name == "redupe findings" {
				source = filepath.Join(dir, "report.json.findings.jsonl")
			}
			input := warc
			if name == "redupe archive" || name == "redupe explicit mount" {
				source = filepath.Join(dir, "bundle.tar")
				var data bytes.Buffer
				w := tar.NewWriter(&data)
				if err := w.WriteHeader(&tar.Header{Name: "source.warc", Size: int64(len(warc)), Mode: 0600}); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Write(warc); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				input = data.Bytes()
			}
			if err := os.WriteFile(source, input, 0600); err != nil {
				t.Fatal(err)
			}
			var args []string
			switch name {
			case "index direct":
				args = []string{"index", "--index-file", source, source}
			case "index directory":
				alias := filepath.Join(dir, "index.cdxj")
				if err := os.Link(source, alias); err != nil {
					t.Fatal(err)
				}
				args = []string{"index", "--index-file", alias, dir}
			case "index source list":
				alias := filepath.Join(dir, "index.cdxj")
				if err := os.Symlink(source, alias); err != nil {
					t.Skipf("creating a symlink: %v", err)
				}
				list := filepath.Join(dir, "sources.txt")
				if err := os.WriteFile(list, []byte(source+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				args = []string{"index", "--index-file", alias, "--source-file-list", list}
			case "redupe archive":
				args = []string{"redupe", "--audit", "--report", source, source}
			case "redupe findings":
				args = []string{"redupe", "--audit", "--report", filepath.Join(dir, "report.json"), source}
			case "redupe explicit mount":
				args = []string{"redupe", "--audit", "--report", source, "--input-file", "tar://" + source, "/"}
			}
			if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "aliases archive input") {
				t.Fatalf("expected archive collision, got %v", err)
			}
			data, err := os.ReadFile(source)
			if err != nil || !bytes.Equal(data, input) {
				t.Fatalf("source changed: %v", err)
			}
		})
	}
}

func TestDedupPublicationFailureLeavesIndexesUncommitted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture checks Unix rename errors")
	}
	const source = "../testdata/warc/single-record.warc"
	for _, mode := range []string{"--one-to-one", "--name-generator=identity"} {
		t.Run(mode, func(t *testing.T) {
			out, work := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(out, "single-record.warc"), 0750); err != nil {
				t.Fatal(err)
			}
			args := []string{"dedup", "--output-dir", out, "--index-dir", work, "--keep-index", "--compress=false",
				"--min-disk-free=0", "--min-index-disk-free=0", "--concurrent-writers=1", mode, source}
			want := "reserve"
			if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected a publication error, got %v", err)
			}
			donor, err := index.NewDigestIndex(work, true, false)
			if donor != nil {
				t.Cleanup(func() { _ = donor.Close() })
			}
			if err == nil || !strings.Contains(err.Error(), "unfinished dedup output") {
				t.Fatalf("expected the donor index to retain its unfinished marker, got %v", err)
			}
			files, err := index.NewFileIndex(work, true, false)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, files)
			key, err := filewalker.SourceLocator(afero.NewOsFs(), source)
			if err != nil {
				t.Fatal(err)
			}
			if cached, err := files.GetFileStats(key); err != nil || cached != nil {
				t.Fatalf("file cached after failed publication: %v, %v", cached, err)
			}
		})
	}
}

func TestIndexDestinationConfiguration(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "warc.yaml")
	db := filepath.Join(root, "db")
	if err := os.WriteFile(config, []byte("index-format: badger\nindex-dir: "+filepath.ToSlash(db)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "--config", config, "index", "../testdata/warc/single-record.warc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(db, "MANIFEST")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "captures.cdxj")
	t.Setenv("WARC_INDEX_FILE", file)
	if err := executeCaptureCommand(t, "index", "../testdata/warc/single-record.warc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("export file was not created: %v", err)
	}
}

func TestIndexDirRoot(t *testing.T) {
	warc, err := os.ReadFile("../testdata/warc/convert.warc")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	t.Chdir(base)
	for _, year := range []string{"2024", "2025"} {
		dir := filepath.Join("warcs", year)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		data := bytes.ReplaceAll(warc, []byte("http://example.test"), []byte("http://example.test/"+year))
		if err := os.WriteFile(filepath.Join(dir, "news.warc"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	rel := filepath.Join("warcs", "2025", "news.warc")
	abs := filepath.Join(base, rel)
	root := filepath.Join(base, "warcs")
	for _, tc := range []struct{ name, root, input, want string }{
		{"both absolute", root, abs, "2025/news.warc"},
		{"relative input", root, rel, "2025/news.warc"},
		{"relative root", "warcs", abs, "2025/news.warc"},
		{"both relative", "warcs", rel, "2025/news.warc"},
		{"basename", "", abs, "news.warc"},
		{"outside", filepath.Join(root, "2024"), rel, "../2025/news.warc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"index", "--index-file", "captures.cdxj", tc.input}
			if tc.root != "" {
				args = append(args, "--dir-root", tc.root)
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile("captures.cdxj")
			if err != nil {
				t.Fatal(err)
			}
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				c, err := cdx.ParseIngestLine([]byte(line))
				if err != nil || c.GetFilename() != tc.want {
					t.Fatalf("filename = %q, want %q, error = %v", c.GetFilename(), tc.want, err)
				}
			}
		})
	}
	if err := executeCaptureCommand(t, "index", "--recursive", "--index-format", "badger", "--index-dir", "db", "--dir-root", root, "warcs"); err != nil {
		t.Fatal(err)
	}
	db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: "db", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, db)
	archives := archiveapi.New(db, cdx.HTTPQueryOptions{ScanLimit: 100, ResultLimit: 100})
	get := func(handler http.Handler, path string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	for _, year := range []string{"2024", "2025"} {
		query := "?url=http://example.test/" + year + "&output=json&fl=filename&limit=1"
		var hit struct {
			Filename string `json:"filename"`
		}
		if err := json.Unmarshal(get(cdx.CDXHandler(db), "/cdx"+query), &hit); err != nil {
			t.Fatal(err)
		}
		if hit.Filename != year+"/news.warc" {
			t.Fatalf("CDX filename = %q for year %s", hit.Filename, year)
		}
		if err := json.Unmarshal(get(archives, "/archives/cdx"+query), &hit); err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join(root, year, "news.warc"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(get(archives, "/archives/"+hit.Filename), want) {
			t.Fatalf("wrong WARC bytes for year %s", year)
		}
	}
}

func TestCommandsWithoutUserDirectories(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("tests Linux user directory resolution")
	}
	for _, name := range []string{"HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(name, "")
	}
	if err := executeCaptureCommand(t, "version"); err != nil {
		t.Fatal(err)
	}
	source := "../testdata/warc/single-record.warc"
	if err := executeCaptureCommand(t, "index", source); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "index", "--index-format", "badger", "--index-dir", t.TempDir(), source); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "index", "--index-format", "badger", source); err == nil || !strings.Contains(err.Error(), "--index-dir") {
		t.Fatalf("missing database directory: got %v", err)
	}
}

func TestWACZRevalidatesAfterParserConfigChange(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "collection.wacz")
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	member, err := z.Create("archive/data.warc")
	if err != nil {
		t.Fatal(err)
	}
	const record = "WARC/1.1\r\nWARC-Type: resource\r\nWARC-Date: 2026-11-17T00:00:00Z\r\nWARC-Record-ID: <urn:example:original>\r\nWARC-Target-URI: foo://bad^host/\r\nContent-Type: text/plain\r\nContent-Length: 0\r\n\r\n\r\n\r\n"
	if _, err := io.WriteString(member, record); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"index", "--index-format", "badger", "--index-dir", filepath.Join(dir, "db"), source}
	t.Setenv("WARC_STRICT", "false")
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARC_STRICT", "true")
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("strict mode reused the permissive checkpoint")
	}
	config := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(config, []byte("lax-host-parsing: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, append(args, "--config", config)...); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("strict mode reused the lax host checkpoint")
	}
}

func resourceBytes(id int) []byte {
	return resourceWithBody(id, strings.Repeat("payload", 500))
}

func resourceWithBody(id int, body string) []byte {
	digest := sha1.Sum([]byte(body))
	return fmt.Appendf(nil, "WARC/1.1\r\nWARC-Type: resource\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/%d\r\nContent-Type: text/plain\r\nWARC-Payload-Digest: sha1:%s\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", id, id, base32.StdEncoding.EncodeToString(digest[:]), len(body), body)
}

func TestDedupOneToOneCollision(t *testing.T) {
	for _, mode := range []string{"--deterministic", "--concurrency=2"} {
		t.Run(mode, func(t *testing.T) {
			out := t.TempDir()
			args := []string{"dedup", "--one-to-one", mode, "--output-dir", out, "--index-dir", t.TempDir(), "--keep-index", "--compress=false", "--min-disk-free=0", "--min-index-disk-free=0"}
			for i := range 2 {
				p := filepath.Join(t.TempDir(), "capture.warc")
				if err := os.WriteFile(p, resourceBytes(i), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, p)
			}
			if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "reserve") {
				t.Fatalf("collision error %v", err)
			}
			data, err := os.ReadFile(filepath.Join(out, "capture.warc"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(data, []byte("WARC-Type: resource")) || bytes.Contains(data, []byte("WARC-Type: revisit")) {
				t.Fatal("published donor lost")
			}
			if err := executeCaptureCommand(t, "audit", out); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetainedDedupSources(t *testing.T) {
	out, work := t.TempDir(), t.TempDir()
	args := []string{"dedup", "--output-dir", out, "--index-dir", work, "--keep-index", "--compress=false", "--min-disk-free=0", "--min-index-disk-free=0"}
	for i := range 2 {
		p := filepath.Join(t.TempDir(), "inputs.zip")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		m, err := z.Create("archive/capture.warc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = m.Write(resourceBytes(i)); err != nil {
			t.Fatal(err)
		}
		if err = z.Close(); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			hook := testhook.Executable(t, "skip")
			if err := executeCaptureCommand(t, append(args, "--open-input-file-hook", hook, p)...); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := executeCaptureCommand(t, append(args, p)...); err != nil {
				t.Fatal(err)
			}
		}
	}
	output := filepath.Join(t.TempDir(), "output.cdxj")
	if err := executeCaptureCommand(t, "index", "--index-file", output, out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(data, []byte("\n")) != 2 || !bytes.Contains(data, []byte("example.org/0")) || !bytes.Contains(data, []byte("example.org/1")) {
		t.Fatalf("captures %s", data)
	}
}

func TestIndexSelectionStopsBeforeMalformedRecord(t *testing.T) {
	p := filepath.Join(t.TempDir(), "partial.warc")
	if err := os.WriteFile(p, append(resourceBytes(0), "WARC/1.1\r\ninvalid\r\n\r\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--limit=1", "--nth=1"} {
		out := filepath.Join(t.TempDir(), "index.cdxj")
		if err := executeCaptureCommand(t, "index", flag, "--post-append", "--index-file", out, p); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out)
		if err != nil || !bytes.Contains(data, []byte("example.org/0")) {
			t.Fatalf("capture %s, %v", data, err)
		}
	}
}

func TestIndexLimitWithPairedRequest(t *testing.T) {
	for _, order := range [][2]string{{"request", "response"}, {"response", "request"}, {"request", "revisit"}, {"revisit", "request"}} {
		t.Run(strings.Join(order[:], "-"), func(t *testing.T) {
			var data bytes.Buffer
			for i, kind := range order {
				const id = "urn:uuid:20add669-b781-4c66-977c-"
				fmt.Fprintf(&data, "WARC/1.1\r\nWARC-Type: %s\r\nWARC-Record-ID: <%s%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\n", kind, id, i)
				if i == 1 {
					fmt.Fprintf(&data, "WARC-Concurrent-To: <%s%012d>\r\n", id, 0)
				}
				block, messageType := "HTTP/1.1 200 OK\r\n\r\nresult", "response"
				switch kind {
				case "request":
					block = "POST / HTTP/1.1\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 3\r\n\r\nx=y"
					messageType = "request"
				case "revisit":
					block = "HTTP/1.1 200 OK\r\n\r\n"
					data.WriteString("WARC-Profile: http://netpreserve.org/warc/1.1/revisit/identical-payload-digest\r\n" +
						"WARC-Payload-Digest: sha1:VL2MMHO4YXUKFWV63YHTWSBM3GXKSQ2N\r\n" +
						"WARC-Refers-To-Target-URI: https://example.org/original\r\nWARC-Refers-To-Date: 2021-01-01T00:00:00Z\r\n")
				}
				fmt.Fprintf(&data, "Content-Type: application/http; msgtype=%s\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", messageType, len(block), block)
			}
			data.WriteString("WARC/1.1\r\ninvalid\r\n\r\n")
			path := filepath.Join(t.TempDir(), "input.warc")
			if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "out.cdxj")
			if err := executeCaptureCommand(t, "index", "--post-append", "--limit=1", "--index-file", out, path); err != nil {
				t.Fatal(err)
			}
			rows, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Count(rows, []byte("\n")) != 1 || !bytes.Contains(rows, []byte("?__wb_method=post&x=y ")) || !bytes.Contains(rows, []byte(`"requestBody":"x=y"`)) {
				t.Fatalf("emitted %s", rows)
			}
		})
	}
}

const hookRejection = "test hook rejected publication"

func rejectingHook(t *testing.T) string {
	t.Helper()
	return testhook.Executable(t, "reject")
}

func TestConversionCheckpointsFollowPublication(t *testing.T) {
	for _, mode := range []string{"disk", "shared-hook", "identity-hook"} {
		t.Run(mode, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "input.warc")
			if err := os.WriteFile(source, resourceBytes(1), 0600); err != nil {
				t.Fatal(err)
			}
			work := t.TempDir()
			args := []string{"convert", "warc", "--keep-index", "--index-dir", work, "--output-dir", t.TempDir(), "--min-disk-free=0", source}
			if mode == "identity-hook" {
				args = append(args, "--name-generator=identity")
			}
			failed := append([]string(nil), args...)
			if mode == "disk" {
				failed = append(failed, "--min-disk-free=200TB")
			} else {
				failed = append(failed, "--close-output-file-hook", rejectingHook(t))
			}
			if err := executeCaptureCommand(t, failed...); err == nil || (mode != "disk" && !strings.Contains(err.Error(), hookRejection)) {
				t.Fatalf("unexpected conversion result: %v", err)
			}
			retry := t.TempDir()
			if err := executeCaptureCommand(t, append(args, "--output-dir", retry)...); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(retry)
			if err != nil || len(entries) != 1 {
				t.Fatalf("retry outputs %v: %v", entries, err)
			}
		})
	}
}

func TestRetrySharedConversionAfterInputFailure(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	good, bad := filepath.Join(dir, "good.warc"), filepath.Join(dir, "bad.warc")
	if err := os.WriteFile(good, append(resourceBytes(1), resourceBytes(2)...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("malformed WARC"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"convert", "warc", "--keep-index", "--index-dir", t.TempDir(), "--output-dir", out,
		"--continue-on-error", "--concurrency=1", "--concurrent-writers=1", "--file-size=4KB",
		"--min-disk-free=0", "--compress=false", good, bad}
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("malformed input was accepted")
	}
	if files, err := os.ReadDir(out); err != nil || len(files) != 0 {
		t.Fatalf("failed run left output %v, error %v", files, err)
	}
	if err := os.WriteFile(bad, resourceBytes(3), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := executeCaptureCommand(t, args...); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("expected three rotated outputs, got %v", files)
	}
	var content bytes.Buffer
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(out, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		content.Write(data)
	}
	for i := 1; i <= 3; i++ {
		if count := bytes.Count(content.Bytes(), fmt.Appendf(nil, "WARC-Target-URI: https://example.org/%d\r\n", i)); count != 1 {
			t.Fatalf("record %d appears %d times", i, count)
		}
	}
}

func TestMountedConversionCheckpoints(t *testing.T) {
	inputs := make([]string, 2)
	for i := range inputs {
		inputs[i] = filepath.Join(t.TempDir(), "collection.wacz")
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		member, err := z.Create("archive/shared.warc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write(resourceBytes(i)); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inputs[i], buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range [][]string{{"convert", "warc"}, {"validate"}} {
		work := t.TempDir()
		args := append(command, "--keep-index", "--index-dir", work, "--concurrency=1")
		if command[0] == "convert" {
			args = append(args, "--output-dir", t.TempDir(), "--min-disk-free=0")
		}
		args = append(args, inputs...)
		for range 2 {
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
		}
		db := openCommandCheckpoints(t, command[0], work)

		for _, input := range inputs {
			key, err := filewalker.MemberLocator([]string{input}, "/archive/shared.warc")
			if err != nil {
				t.Fatal(err)
			}
			result, err := db.GetFileStats(key)
			if err != nil || result == nil {
				t.Fatalf("missing checkpoint for %s: %v", key, err)
			}
		}
	}
}

func TestIncompleteHeaderPreservesPublishedIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.warc")
	out := filepath.Join(t.TempDir(), "index.cdxj")
	baseline := []byte("previous generation")
	if err := os.WriteFile(out, baseline, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(resourceBytes(0), "WARC/1.1"...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "index", "--index-file", out, path); err == nil {
		t.Fatal("accepted truncated record")
	}
	data, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(data, baseline) {
		t.Fatalf("previous generation changed: %v", err)
	}
}

func TestTruncationPreservesBadgerGeneration(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%t", compressed), func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(t.TempDir(), "archive.warc")
			member := func(data []byte) []byte {
				if !compressed {
					return data
				}
				var b bytes.Buffer
				w := gzip.NewWriter(&b)
				if _, err := w.Write(data); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				return b.Bytes()
			}
			if compressed {
				source += ".gz"
			}
			args := []string{"index", "--index-format=badger", "--index-dir", dir, source}
			write := func(data []byte) {
				t.Helper()
				if err := os.WriteFile(source, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(member(resourceBytes(0)))
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			write(append(member(resourceBytes(1)), member([]byte("WARC/1.1"))...))
			if err := executeCaptureCommand(t, args...); err == nil {
				t.Fatal("published incomplete source")
			}
			db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dir, ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, db)
			var urls []string
			if err := db.Scan(t.Context(), "", "", func(c *cdx.Capture) error { urls = append(urls, c.GetUri()); return nil }); err != nil {
				t.Fatal(err)
			}
			if len(urls) != 1 || urls[0] != "https://example.org/0" {
				t.Fatalf("visible captures: %v", urls)
			}
		})
	}
}

func TestConversionIdentityUsesFirstRecordDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "item.warc")
	later := bytes.ReplaceAll(resourceBytes(2), []byte("2022-01"), []byte("2023-01"))
	if err := os.WriteFile(path, append(resourceBytes(1), later...), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--name-generator=identity", "--one-to-one"} {
		out := t.TempDir()
		args := []string{"convert", "warc", mode, "--output-dir", out, "--compress=false", "--subdir-pattern={YYYY}", "--min-disk-free=0", path}
		if err := executeCaptureCommand(t, args...); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(out, "2022", "item.warc")
		before, err := os.ReadFile(dest)
		if err != nil || !bytes.Contains(before, []byte("example.org/1")) || !bytes.Contains(before, []byte("example.org/2")) {
			t.Fatalf("identity output %s: %v", dest, err)
		}
		if err := executeCaptureCommand(t, args...); err == nil {
			t.Fatal("overwrote published WARC")
		}
		after, err := os.ReadFile(dest)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("published WARC changed")
		}
		if files, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(files) != 1 {
			t.Fatalf("publication left files %v, %v", files, err)
		}
	}
}

func TestDedupIncompleteSourceRemainsUncheckpointed(t *testing.T) {
	source := filepath.Join(t.TempDir(), "input.warc")
	work := t.TempDir()
	run := func(work, out string) error {
		return executeCaptureCommand(t, "dedup", "--keep-index", "--index-dir", work, "--output-dir", out, "--one-to-one", "--compress=false", "--min-disk-free=0", "--min-index-disk-free=0", source)
	}
	if err := os.WriteFile(source, append(resourceBytes(0), "WARC/1.1"...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(work, t.TempDir()); err == nil {
		t.Fatal("accepted incomplete source")
	}
	files, err := index.NewFileIndex(work, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, files)
	key, err := filewalker.SourceLocator(afero.NewOsFs(), source)
	if err != nil {
		t.Fatal(err)
	}
	result, err := files.GetFileStats(key)
	if err != nil || result != nil {
		t.Fatalf("checkpoint %v: %v", result, err)
	}
	if err := os.WriteFile(source, append(resourceBytes(0), resourceBytes(1)...), 0600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := run(t.TempDir(), out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "input.warc"))
	if err != nil || !bytes.Contains(data, []byte("example.org/1")) {
		t.Fatalf("repaired capture missing: %v", err)
	}
}

func TestFullFileCoverageAndRetry(t *testing.T) {
	for _, command := range []string{"validate", "convert"} {
		t.Run(command, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "input.warc")
			work := t.TempDir()
			args := []string{command}
			if command == "convert" {
				args = append(args, "warc", "--output-dir", t.TempDir(), "--min-disk-free=0")
			}
			if err := os.WriteFile(source, append(resourceBytes(1), "WARC/1.1"...), 0600); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, append(args, "--limit=1", source)...); err != nil {
				t.Fatal(err)
			}
			if command == "validate" {
				if err := executeCaptureCommand(t, append(args, "--record-type=response", source)...); err == nil {
					t.Fatal("filtered scan accepted truncated input")
				}
			}
			out := t.TempDir()
			if command == "convert" {
				args = append(args, "--one-to-one", "--compress=false", "--output-dir", out)
			}
			args = append(args, "--keep-index", "--index-dir", work, source)
			if err := executeCaptureCommand(t, args...); err == nil {
				t.Fatal("accepted truncated input")
			}
			if command == "convert" {
				entries, err := os.ReadDir(out)
				if err != nil || len(entries) != 0 {
					t.Fatalf("partial output: %v, %v", entries, err)
				}
			}
			repaired := append(resourceBytes(1), resourceBytes(2)...)
			if err := os.WriteFile(source, append(repaired, "\r\n"...), 0600); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			if command == "convert" {
				data, err := os.ReadFile(filepath.Join(out, "input.warc"))
				if err != nil || !bytes.Contains(data, []byte("example.org/1")) || !bytes.Contains(data, []byte("example.org/2")) {
					t.Fatalf("incomplete retry output: %v", err)
				}
			}
			files := openCommandCheckpoints(t, command, work)

			result, err := files.GetFileStats(source)
			if err != nil || result == nil || result.Records() != 2 {
				t.Fatalf("checkpoint = %v, %v", result, err)
			}
		})
	}
}

func TestIdentityRetryAfterMissingInput(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	first, second := filepath.Join(dir, "one.warc"), filepath.Join(dir, "two.warc")
	if err := os.WriteFile(first, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"convert", "warc", "--one-to-one", "--keep-index", "--compress=false", "--min-disk-free=0", "--index-dir", t.TempDir(), "--output-dir", out, first, second}
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("missing input accepted")
	}
	if err := os.WriteFile(second, resourceBytes(2), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(out, filepath.Base(path))); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConversionCheckpointRequiresOutput(t *testing.T) {
	for _, oneToOne := range []bool{true, false} {
		t.Run(fmt.Sprintf("one-to-one=%t", oneToOne), func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "input.warc")
			if err := os.WriteFile(source, resourceBytes(1), 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "out")
			if err := os.Mkdir(out, 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"convert", "warc", fmt.Sprintf("--one-to-one=%t", oneToOne), "--keep-index", "--compress=false", "--min-disk-free=0", "--index-dir", t.TempDir(), "--output-dir", out, "--subdir-pattern={YYYY}", source}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatalf("resume with published output: %v", err)
			}
			if err := os.Rename(out, out+"-previous"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(out, 0700); err != nil {
				t.Fatal(err)
			}
			if !oneToOne {
				newInput := filepath.Join(filepath.Dir(source), "new.warc")
				if err := os.WriteFile(newInput, resourceBytes(2), 0600); err != nil {
					t.Fatal(err)
				}
				err := executeCaptureCommand(t, append(args[:len(args)-1], "--concurrency=1", newInput, source)...)
				if err == nil || !strings.Contains(err.Error(), "has no WARC files") {
					t.Fatalf("resume without shared output returned %v", err)
				}
				if entries, err := os.ReadDir(out); err != nil || len(entries) != 0 {
					t.Fatalf("failed resume wrote output: %v, %v", entries, err)
				}
				return
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(out, "2022", "input.warc")
			if data, err := os.ReadFile(output); err != nil || !bytes.Contains(data, []byte("example.org/1")) {
				t.Fatalf("missing reconstructed output: %v", err)
			}
			if err := os.WriteFile(source, append(resourceBytes(1), resourceBytes(2)...), 0600); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "changed since its checkpoint") {
				t.Fatalf("resume with a changed source returned %v", err)
			}
		})
	}
}

func TestContinuePastBadArchives(t *testing.T) {
	for _, name := range []string{"validate", "convert", "dedup"} {
		t.Run(name, func(t *testing.T) {
			dir, work, out := t.TempDir(), t.TempDir(), t.TempDir()
			bad := filepath.Join(dir, "bad.zip")
			other := filepath.Join(t.TempDir(), "other.zip")
			good := filepath.Join(dir, "good.warc")
			for _, p := range []string{bad, other} {
				if err := os.WriteFile(p, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(good, resourceBytes(1), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{name}
			if name == "convert" {
				args = append(args, "warc")
			}
			if name != "validate" {
				args = append(args, "--min-disk-free=0", "--output-dir", out, "--one-to-one", "--compress=false")
			}
			err := executeCaptureCommand(t, append(args, "--keep-index", "--index-dir", work, "--continue-on-error", other, dir)...)
			if err == nil || !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), other) {
				t.Fatalf("walk error = %v", err)
			}
			if name != "validate" {
				if _, err := os.Stat(filepath.Join(out, "good.warc")); err != nil {
					t.Fatal(err)
				}
				return
			}
			files := openCommandCheckpoints(t, name, work)

			r, err := files.GetFileStats(good)
			if err != nil || r == nil || r.Records() != 1 {
				t.Fatalf("good input = %v, %v", r, err)
			}
		})
	}
}

func TestServeReturnsQueuedIngestionFailure(t *testing.T) {
	dir := t.TempDir()
	for i := range 5 {
		raw := resourceBytes(i)
		if i == 0 {
			raw = append(raw, "WARC/1.1"...)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.warc", i)), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	err := executeCaptureCommand(t, "serve", "--address=127.0.0.1:0", "--concurrency=1", "--index-dir", t.TempDir(), dir)
	if tail, ok := errors.AsType[*gowarc.IncompleteRecordError](err); !ok || !tail.Final || tail.Stage != gowarc.RecordVersion {
		t.Fatalf("serve = %v", err)
	}
}

func TestFulltextIndexesMixedCaseResources(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "resources.warc")
	second := bytes.Replace(resourceWithBody(2, "northern lights"), []byte("text/plain"), []byte("Text/Plain; charset=UTF-8"), 1)
	if err := os.WriteFile(source, append(resourceWithBody(1, "northern summer"), second...), 0600); err != nil {
		t.Fatal(err)
	}
	textDir := filepath.Join(dir, "text")
	if err := executeCaptureCommand(t, "index", "--index-format=badger", "--index-dir", dir, "--fulltext", "--fulltext-dir", textDir, source); err != nil {
		t.Fatal(err)
	}
	idx, err := fulltext.Open(textDir)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)
	hits, err := idx.Search(t.Context(), fulltext.Request{Query: "northern"})
	if err != nil || hits.Total != 2 {
		t.Fatalf("search = %+v, %v", hits, err)
	}
}

func TestIdentityCheckpointIsolatesHookFailure(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	hook := testhook.Executable(t, "reject-bad")
	good, bad := filepath.Join(dir, "good.warc"), filepath.Join(dir, "bad.warc")
	for i, path := range []string{good, bad} {
		if err := os.WriteFile(path, resourceBytes(i), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err := executeCaptureCommand(t, "convert", "warc", "--one-to-one", "--keep-index", "--continue-on-error", "--concurrency=2", "--index-dir", work, "--output-dir", t.TempDir(), "--min-disk-free=0", "--close-output-file-hook", hook, good, bad)
	if err == nil {
		t.Fatal("accepted failed hook")
	}
	files, err := index.NewFileIndex(work, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, files)
	for _, path := range []string{good, bad} {
		r, err := files.GetFileStats(path)
		if err != nil || (r != nil) != (path == good) {
			t.Fatalf("%s checkpoint = %v, %v", path, r, err)
		}
	}
}

func TestIndexRejectsAmbiguousTarBeforePublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch.tar")
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	for id := range 2 {
		body := resourceBytes(id)
		if err := tw.WriteHeader(&tar.Header{Name: "capture.warc", Mode: 0600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	err := executeCaptureCommand(t, "index", "--index-format", "badger", "--index-dir", dir, path)
	if err == nil || !strings.Contains(err.Error(), "capture.warc") {
		t.Fatalf("index: %v", err)
	}
	db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dir, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, db)
	if err = db.Scan(t.Context(), "", "", func(*cdx.Capture) error { return fmt.Errorf("capture published") }); err != nil {
		t.Fatal(err)
	}
}

func TestRepairedConversionResumes(t *testing.T) {
	for _, command := range []string{"repair", "convert warc -R"} {
		t.Run(command, func(t *testing.T) {
			out := t.TempDir()
			args := append(strings.Fields(command), "--one-to-one", "--keep-index", "--compress=false", "--min-disk-free=0", "--output-dir", out, "--index-dir", t.TempDir(), "../testdata/warc/convert.warc")
			// Both modes report the short separator. Deprecated conversion
			// also reports four original digest mismatches.
			want := "completed with 1 error"
			if command != "repair" {
				want = "completed with 5 errors"
			}
			if err := executeCaptureCommand(t, args...); err == nil || (command == "repair" && !strings.Contains(err.Error(), "invalid end of record marker")) {
				t.Fatalf("first run: %v", err)
			}
			path := filepath.Join(out, "convert.warc")
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("cached diagnostics: %v", err)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
				t.Fatalf("output changed on retry: %v", err)
			}
		})
	}
}

func TestNativeCloseHookControlsPublication(t *testing.T) {
	hook := rejectingHook(t)
	for _, ext := range []string{".warc", ".wacz"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(t.TempDir(), "input"+ext)
			for _, step := range []struct {
				id      int
				reject  bool
				visible int
			}{{1, true, 0}, {1, false, 1}, {2, true, 1}, {2, false, 2}} {
				body := resourceBytes(step.id)
				if ext == ".wacz" {
					var data bytes.Buffer
					z := zip.NewWriter(&data)
					w, e := z.Create("archive/input.warc")
					if e != nil {
						t.Fatal(e)
					}
					if _, e = w.Write(body); e != nil {
						t.Fatal(e)
					}
					if e = z.Close(); e != nil {
						t.Fatal(e)
					}
					body = data.Bytes()
				}
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
				args := []string{"index", "--index-format", "badger", "--index-dir", dir, path}
				if step.reject {
					args = append(args, "--close-input-file-hook", hook)
				}
				if err := executeCaptureCommand(t, args...); (err != nil) != step.reject || (step.reject && !strings.Contains(err.Error(), hookRejection)) {
					t.Fatalf("ingest: %v", err)
				}
				db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dir, ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				err = db.Scan(t.Context(), "", "", func(c *cdx.Capture) error { ids = append(ids, c.GetRid()); return nil })
				for id := 1; id <= 2; id++ {
					rid := fmt.Sprintf("urn:uuid:20add669-b781-4c66-977c-%012d", id)
					ref, e := db.StorageRefById(t.Context(), rid)
					if e != nil || (ref != "") != (step.visible == id) {
						t.Errorf("visible=%d lookup %s: %q, %v", step.visible, rid, ref, e)
					}
				}
				if closeErr := db.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil || len(ids) != min(1, step.visible) {
					t.Fatalf("visible=%d captures=%v: %v", step.visible, ids, err)
				}
			}
		})
	}
}

func TestDedupDiscardsIncompleteIdentity(t *testing.T) {
	out := t.TempDir()
	src := filepath.Join(t.TempDir(), "input.warc")
	run := func() error {
		return executeCaptureCommand(t, "dedup", "--one-to-one", "--compress=false", "--min-disk-free=0", "--min-index-disk-free=0", "--index-dir", t.TempDir(), "--output-dir", out, src)
	}
	if err := os.WriteFile(src, append(resourceBytes(1), "broken suffix"...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("accepted incomplete input")
	}
	files, err := os.ReadDir(out)
	if err != nil || len(files) != 0 {
		t.Fatalf("partial publication %v, %v", files, err)
	}
	if err = os.WriteFile(src, append(resourceBytes(1), resourceBytes(2)...), 0600); err != nil {
		t.Fatal(err)
	}
	if err = run(); err != nil {
		t.Fatal(err)
	}
	if err = executeCaptureCommand(t, "audit", out); err != nil {
		t.Fatal(err)
	}
}

func forcedInput(t *testing.T, gap bool) string {
	t.Helper()
	var compressed bytes.Buffer
	for i := 1; i <= 3; i++ {
		record := resourceBytes(i)
		if i == 2 && gap {
			compressed.WriteString("boundary junk")
			continue
		}
		if i == 2 {
			record = bytes.Replace(record, []byte("WARC-Type: resource"), []byte("WARC-Type: unknown"), 1)
		}
		z := gzip.NewWriter(&compressed)
		if _, err := z.Write(record); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(t.TempDir(), "input.warc.gz")
	if err := os.WriteFile(src, compressed.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestForceDoesNotSkipStrictFailures(t *testing.T) {
	src := forcedInput(t, false)
	for _, command := range []string{"cat", "ls", "validate", "convert warc"} {
		t.Run(command, func(t *testing.T) {
			args := append(strings.Fields(command), "--strict", "--force", "--nth", "2", src)
			if command == "convert warc" {
				args = append(args, "--one-to-one", "--output-dir", t.TempDir(), "--min-disk-free=0")
			}
			if err := executeCaptureCommand(t, args...); err == nil {
				t.Fatal("force skipped strict validation failure")
			}
		})
	}
}

func TestForcedCommandsReachLastMember(t *testing.T) {
	src := forcedInput(t, true)
	for _, command := range []string{"cat", "ls"} {
		for _, tc := range []struct {
			name        string
			flags       []string
			first, last bool
		}{
			{"force", []string{"--force"}, true, true},
			{"nth", []string{"--force", "--nth", "2"}, false, true},
			{"strict", nil, true, false},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				output, err := os.CreateTemp(t.TempDir(), "stdout")
				if err != nil {
					t.Fatal(err)
				}
				previous := os.Stdout
				os.Stdout = output
				defer func() { os.Stdout = previous; testcheck.Close(t, output) }()
				args := append([]string{command, "--strict", src}, tc.flags...)
				if err := executeCaptureCommand(t, args...); (err == nil) != tc.last {
					t.Fatalf("last member expected=%t, error=%v", tc.last, err)
				}
				data, err := os.ReadFile(output.Name())
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(data, []byte("https://example.org/1")) != tc.first || bytes.Contains(data, []byte("https://example.org/3")) != tc.last || bytes.Contains(data, []byte("https://example.org/2")) {
					t.Fatalf("unexpected output: %s", data)
				}
			})
		}
	}
	for _, command := range []string{"convert", "validate"} {
		idx := t.TempDir()
		args := []string{command}
		out := t.TempDir()
		if command == "convert" {
			args = append(args, "warc", "--one-to-one", "--compress=false", "--output-dir", out, "--min-disk-free=0")
		}
		args = append(args, "--strict", "--force", "--keep-index", "--index-dir", idx, src)
		if err := executeCaptureCommand(t, args...); err == nil {
			t.Fatal("gap was not reported")
		}
		if command == "convert" {
			if data, err := os.ReadFile(filepath.Join(out, "input.warc")); err != nil || !bytes.Contains(data, []byte("https://example.org/3")) {
				t.Fatalf("missing recovered output: %v", err)
			}
		}
		files := openCommandCheckpoints(t, command, idx)
		r, err := files.GetFileStats(src)
		testcheck.Close(t, files)
		if command == "convert" {
			if err != nil || r != nil {
				t.Fatalf("unexpected conversion checkpoint %v, %v", r, err)
			}
			continue
		}
		if err := executeCaptureCommand(t, "validate", "--strict", "--keep-index", "--index-dir", idx, src); err == nil {
			t.Fatal("strict retry accepted malformed member")
		}
		if err != nil || r == nil || r.Records() != 2 || r.ErrorCount() != 1 {
			t.Fatalf("%s checkpoint %v, %v", command, r, err)
		}
	}
}

func TestIndexFiltersResourceFields(t *testing.T) {
	src := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(src, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		flag, value string
		want        bool
	}{{"--mime-type", "text/plain", true}, {"--response-code", "404", false}} {
		out := filepath.Join(t.TempDir(), "out.cdxj")
		if err := executeCaptureCommand(t, "index", tc.flag, tc.value, "--index-file", out, src); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out)
		if err != nil || (len(data) > 0) != tc.want {
			t.Fatalf("%s output %q, %v", tc.flag, data, err)
		}
	}
}

func TestRepeatedDonorID(t *testing.T) {
	dir, out, work := t.TempDir(), t.TempDir(), t.TempDir()
	args := []string{"dedup", "--deterministic", "--compress=false", "--one-to-one", "--min-disk-free=0", "--min-size-gain=0", "--keep-index", "--index-dir", work, "--output-dir", out}
	for i, id := range []int{1, 1, 2} {
		name := filepath.Join(dir, fmt.Sprintf("%d.warc", i))
		if err := os.WriteFile(name, resourceBytes(id), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, name)
	}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	files := openCommandCheckpoints(t, "dedup", work)
	var duplicates int64
	for i := range 3 {
		key, err := filewalker.SourceLocator(afero.NewOsFs(), filepath.Join(dir, fmt.Sprintf("%d.warc", i)))
		if err != nil {
			t.Fatal(err)
		}
		stats, err := files.GetFileStats(key)
		if err != nil || stats == nil {
			t.Fatalf("checkpoint: %v", err)
		}
		duplicates += stats.Duplicates()
		data, err := os.ReadFile(filepath.Join(out, fmt.Sprintf("%d.warc", i)))
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if !bytes.Contains(data, []byte("WARC-Type: resource")) || !bytes.Contains(data, []byte(strings.Repeat("payload", 500))) {
				t.Fatal("missing full donor copy")
			}
		} else if !bytes.Contains(data, []byte("WARC-Refers-To: <urn:uuid:20add669-b781-4c66-977c-000000000001>")) || !bytes.Contains(data, []byte("WARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-000000000002>")) {
			t.Fatal("incorrect revisit IDs")
		}
	}
	if duplicates != 1 {
		t.Fatalf("duplicate count = %d", duplicates)
	}
	if err := executeCaptureCommand(t, "audit", out); err != nil {
		t.Fatal(err)
	}
	database := t.TempDir()
	for _, conflict := range []bool{false, true} {
		if conflict {
			path := filepath.Join(out, "1.warc")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.Replace(raw, []byte("WARC-Type:"), []byte("X-Additional: different\r\nWARC-Type:"), 1)
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := executeCaptureCommand(t, "index", "--index-format=badger", "--index-dir", database, out); err != nil {
			t.Fatal(err)
		}
		db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: database, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		core := coreserver.Handler{Index: db, Loader: &loader.Loader{StorageRefResolver: db, RecordLoader: loader.FileStorageLoader{ValidateSource: db.ValidateArchiveSource}}}
		router := httprouter.New()
		for _, route := range core.Routes() {
			router.Handler(route.Method, route.Path, route.Handler)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/record/urn:uuid:20add669-b781-4c66-977c-000000000002", nil))
		testcheck.Close(t, db)
		if conflict {
			if w.Code != 500 || !strings.Contains(w.Body.String(), "ambiguous record ID") {
				t.Fatal(w.Code, w.Body.String())
			}
		} else if w.Code != 200 || !strings.Contains(w.Body.String(), strings.Repeat("payload", 500)) {
			t.Fatal(w.Code, w.Body.String())
		}
	}

}

func TestRedupeSymlinkContainment(t *testing.T) {
	source := t.TempDir()
	inside := filepath.Join(source, "published")
	if err := os.Mkdir(inside, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(source, alias); err != nil {
		t.Skip(err)
	}
	for _, pair := range [][2]string{{source, filepath.Join(alias, "published")}, {alias, inside}} {
		if err := executeCaptureCommand(t, "redupe", "-r", "--output-dir", pair[1], pair[0]); err == nil || !strings.Contains(err.Error(), "outside source") {
			t.Fatalf("overlapping paths: %v", err)
		}
	}
	entries, err := os.ReadDir(inside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("published entries %v, %v", entries, err)
	}
}

func TestZipIndexCollisionPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "input.zip")
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for i := range 2 {
		m, err := w.Create("same.warc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = m.Write(resourceBytes(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "index.cdxj")
	if err := os.WriteFile(target, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, "index", "--index-file", target, name); err == nil || !strings.Contains(err.Error(), "same.warc") {
		t.Fatalf("collision: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "previous" {
		t.Fatalf("published %q, %v", data, err)
	}
}

func zipWithMembers(t *testing.T, members map[string][]byte) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for name, body := range members {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	testcheck.Close(t, w)
	return data.Bytes()
}
func TestLiteralMountSeparatorInputs(t *testing.T) {
	dir := t.TempDir()
	outer := filepath.Join(dir, "a.zip")
	sibling := outer + "!"
	if err := os.Mkdir(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	sibling = filepath.Join(sibling, "p.wacz")
	pack := func(id int) []byte {
		return zipWithMembers(t, map[string][]byte{"archive/a.warc": resourceBytes(id)})
	}
	for path, raw := range map[string][]byte{outer: zipWithMembers(t, map[string][]byte{"p.wacz": pack(1)}), sibling: pack(2)} {
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, paths := range [][]string{{outer, sibling, outer}, {sibling, outer, sibling}} {
		out := filepath.Join(t.TempDir(), "rows")
		if err := executeCaptureCommand(t, append([]string{"index", "--index-file", out}, paths...)...); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out)
		if err != nil || bytes.Count(data, []byte("\n")) != 2 {
			t.Fatal(string(data), err)
		}
	}
}
func TestWACZStagingDuplicates(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "p.wacz")
	database := filepath.Join(dir, "db")
	row := `org,example)/ 20200101000000 {"url":"https://example.org/","filename":"a.warc","offset":"0","length":"1","custom":"first"}` + "\n"
	rows := strings.Repeat(row, 257)
	write := func() {
		t.Helper()
		raw := zipWithMembers(t, map[string][]byte{"archive/a.warc": resourceBytes(1), "indexes/a.cdxj": []byte(rows)})
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	args := []string{"index", "--index-format=badger", "--index-dir", database, file}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	rows += strings.Replace(row, "first", "second", 1)
	write()
	if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "conflicting capture") {
		t.Fatal(err)
	}
	var unsorted bytes.Buffer
	viper.Reset()
	app := newTestApplication()
	app.Root.SetOut(&unsorted)
	app.Root.SetArgs([]string{"index", file})
	if err := app.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Count(unsorted.String(), "first") != 257 || strings.Count(unsorted.String(), "second") != 1 {
		t.Fatal("unsorted export lost embedded rows")
	}
	out := filepath.Join(dir, "out.cdxj")
	if err := executeCaptureCommand(t, "index", "--index-file", out, file); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil || bytes.Count(data, []byte("\n")) != 2 {
		t.Fatal(err, string(data))
	}
	db, err := cdxstore.Open(t.Context(), cdxstore.Options{Dir: database, Format: "badger", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, db)
	var exported bytes.Buffer
	if err = db.Export(t.Context(), &exported); err != nil || strings.Count(exported.String(), "first") != 1 || strings.Contains(exported.String(), "second") {
		t.Fatal(err, exported.String())
	}
}
func TestFulltextRejectsBeforeIngestion(t *testing.T) {
	opts := cdxstore.Options{Dir: t.TempDir(), Format: "badger", IndexOnly: true}
	db, err := cdxstore.Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	const row = `org,example)/ 20200101000000 {"url":"https://example.org/","filename":"old.warc","offset":"0","length":"1"}`
	if _, err = db.Upload(t.Context(), strings.NewReader(row), cdxstore.UploadOptions{}); err != nil {
		t.Fatal(err)
	}
	var before, after bytes.Buffer
	if err = db.Export(t.Context(), &before); err != nil {
		t.Fatal(err)
	}
	testcheck.Close(t, db)
	if err = executeCaptureCommand(t, "index", "--fulltext", "--index-format=badger", "--index-dir", opts.Dir, "../testdata/warc/convert.warc"); err == nil {
		t.Fatal("accepted index-only database")
	}
	db, err = cdxstore.Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, db)
	if err = db.Export(t.Context(), &after); err != nil || after.String() != before.String() {
		t.Fatal(err, after.String())
	}
	stats, err := db.Stats(t.Context())
	if err != nil || stats.Captures != int64(1) {
		t.Fatal(err, stats)
	}
}

func TestLongNativeKeysExportAndReingest(t *testing.T) {
	t.Cleanup(viper.Reset)
	dir := t.TempDir()
	input := filepath.Join(dir, "native.warc")
	path := strings.Repeat("x", 100000)
	record := bytes.Replace(resourceBytes(1), []byte("https://example.org/1"), []byte("filedesc:sample "+path), 1)
	if err := os.WriteFile(input, record, 0600); err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(dir, "native.wacz")
	if err := os.WriteFile(pack, zipWithMembers(t, map[string][]byte{"archive/native.warc": record}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARC_LONG_URL_KEYS", "skip")
	for _, source := range []string{input, pack} {
		for _, pywb := range []bool{false, true} {
			out := filepath.Join(dir, "export.cdxj.gz")
			args := []string{"index", "--index-file", out}
			if pywb {
				args = append(args, "--pywb")
			}
			if err := executeCaptureCommand(t, append(args, source)...); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(out)
			if err != nil {
				t.Fatal(err)
			}
			reader, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(reader)
			testcheck.Close(t, reader)
			testcheck.Close(t, f)
			if err != nil || !bytes.HasPrefix(b, []byte("filedesc:sample%20"+path+" ")) {
				t.Fatalf("long native key missing in %s, pywb=%v: %v", source, pywb, err)
			}
		}
	}
	dbdir := filepath.Join(dir, "db")
	for _, policy := range []string{"skip", "preserve"} {
		if err := executeCaptureCommand(t, "index", "--index-format=badger", "--long-url-keys="+policy, "--index-dir", dbdir, input); err != nil {
			t.Fatal(err)
		}
		db, err := cdxstore.Open(t.Context(), cdxstore.Options{Dir: dbdir, Format: "badger", ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var got int
		err = db.Scan(t.Context(), "", "", func(c *cdx.Capture) error { got++; return nil })
		testcheck.Close(t, db)
		if err != nil || (got == 1) != (policy == "preserve") {
			t.Fatalf("%s: %d captures, %v", policy, got, err)
		}
	}
}

func TestSkippedLongKeyStopsAtSelectedRecord(t *testing.T) {
	for _, flag := range []string{"--nth=1", "--limit=1"} {
		t.Run(flag, func(t *testing.T) {
			t.Cleanup(viper.Reset)
			dir := t.TempDir()
			input := filepath.Join(dir, "nth.warc")
			record := bytes.Replace(resourceBytes(1), []byte("example.org/1"), []byte("example.org/"+strings.Repeat("x", 90000)), 1)
			if err := os.WriteFile(input, append(record, []byte("malformed next record\r\n")...), 0600); err != nil {
				t.Fatal(err)
			}
			dbdir := filepath.Join(dir, "db")
			if err := executeCaptureCommand(t, "index", flag, "--index-format=badger", "--long-url-keys=skip", "--index-dir", dbdir, input); err != nil {
				t.Fatal(err)
			}
			db, err := cdxstore.Open(t.Context(), cdxstore.Options{Dir: dbdir, Format: "badger", ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, db)
			if err := db.Scan(t.Context(), "", "", func(*cdx.Capture) error { return fmt.Errorf("unexpected capture") }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRedupeByteSizeFlags(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a.warc")
	if err := os.WriteFile(src, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	out := filepath.Join(root, "out")
	args := []string{"redupe", "--index-dir", work, "--output-dir", out, src}
	for _, flag := range []string{"--file-size", "--min-size-gain"} {
		for _, audit := range []string{"--audit=true", "--audit=false"} {
			err := executeCaptureCommand(t, append(args, audit, flag, "oops")...)
			if err == nil || !strings.Contains(err.Error(), flag) || !strings.Contains(err.Error(), "oops") {
				t.Fatalf("%s %s: %v", audit, flag, err)
			}
			for _, dir := range []string{work, out} {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("unexpected directory %s: %v", dir, err)
				}
			}
		}
	}

	if err := executeCaptureCommand(t, append(args, "--file-size", "1 GB")...); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, append(args, "--file-size", "2GB")...); err == nil || !strings.Contains(err.Error(), "effective configuration changed") {
		t.Fatalf("changed file size: %v", err)
	}
	report := filepath.Join(root, "report.json")
	if err := executeCaptureCommand(t, append(args, "--file-size", "1024MB", "--report", report)...); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var actual struct {
		Configuration struct {
			FileSize int64 `json:"file_size"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(data, &actual); err != nil {
		t.Fatal(err)
	}
	if actual.Configuration.FileSize != 1<<30 {
		t.Fatalf("unexpected report: %s", data)
	}
}

func TestRedupePreviewLeavesOnlyReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(path, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	work, out := t.TempDir(), t.TempDir()
	for _, verify := range []string{"--verify-payloads=false", "--verify-payloads=true"} {
		if err := executeCaptureCommand(t, "redupe", "--index-dir", work, "--output-dir", out, "--audit", verify, path); err != nil {
			t.Fatal(err)
		}
		if files, err := filepath.Glob(filepath.Join(work, "inventory-*")); err != nil || len(files) != 0 {
			t.Fatalf("preview left scratch: %v, %v", files, err)
		}
		if files, err := os.ReadDir(out); err != nil || len(files) != 0 {
			t.Fatalf("preview published output: %v, %v", files, err)
		}
	}
	if err := executeCaptureCommand(t, "redupe", "--index-dir", work, "--output-dir", out, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "2022", "completion.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "2022", "manifest.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest should be opt-in: %v", err)
	}
}

func TestRedupeRestartRejectsChangedInputs(t *testing.T) {
	for _, change := range []string{"added", "removed", "modified", "container", "interval", "anchor", "selection"} {
		t.Run(change, func(t *testing.T) {
			src, work, out := t.TempDir(), t.TempDir(), t.TempDir()
			path := filepath.Join(src, "a.warc")
			data := resourceBytes(1)
			if change == "container" {
				path = filepath.Join(src, "inputs.zip")
				data = zipWithMembers(t, map[string][]byte{"a.warc": data})
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"redupe", "--index-dir", work, "--output-dir", out, src}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			var err error
			switch change {
			case "added":
				err = os.WriteFile(filepath.Join(src, "b.warc"), resourceBytes(2), 0600)
			case "removed":
				err = os.Remove(path)
				if err == nil {
					err = os.WriteFile(filepath.Join(src, "b.warc"), resourceBytes(2), 0600)
				}
			case "modified":
				var before os.FileInfo
				before, err = os.Stat(path)
				if err == nil {
					err = os.WriteFile(path, resourceBytes(2), 0600)
				}
				if err == nil {
					err = os.Chtimes(path, before.ModTime(), before.ModTime())
				}
			case "container":
				err = os.Chtimes(path, time.Unix(123, 0), time.Unix(123, 0))
			case "interval":
				args = append(args, "--interval=month")
			case "anchor":
				args = append(args, "--anchor=2020-02-01")
			case "selection":
				args = append(args, "--recursive")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "effective configuration changed") {
				t.Fatalf("unexpected rewrite result %v", err)
			}
		})
	}
}

func TestDedupMissingDigestModes(t *testing.T) {
	for _, mode := range []string{"default", "--add-missing-digests", "-R", "both", "config"} {
		t.Run(mode, func(t *testing.T) {
			out, work := t.TempDir(), t.TempDir()
			path := filepath.Join(t.TempDir(), "source.warc")
			originalDigest := sha1.Sum([]byte(strings.Repeat("payload", 500)))
			declared := []byte("WARC-Payload-Digest: sha1:" + base32.StdEncoding.EncodeToString(originalDigest[:]))
			var input []byte
			for id := 1; id <= 5; id++ {
				rec := resourceBytes(id)
				switch id {
				case 1, 2:
					start := bytes.Index(rec, []byte("WARC-Payload-Digest:"))
					end := start + bytes.Index(rec[start:], []byte("\r\n")) + 2
					rec = append(rec[:start], rec[end:]...)
				case 5:
					rec = bytes.Replace(rec, []byte("payloadpayload"), []byte("alteredpayload"), 1)
				}
				input = append(input, rec...)
			}
			if err := os.WriteFile(path, input, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"dedup", "--one-to-one", "--compress=false", "--deterministic", "--min-size-gain=0", "--index-dir", work, "--output-dir", out, path}
			switch mode {
			case "both":
				args = append(args, "-R", "--add-missing-digests")
			case "config":
				cfg := filepath.Join(work, "config.yaml")
				if err := os.WriteFile(cfg, []byte("repair: true\n"), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--config", cfg)
			case "default":
			default:
				args = append(args, mode)
			}
			viper.Reset()
			t.Cleanup(viper.Reset)
			app := newTestApplication()
			var diagnostics bytes.Buffer
			app.Root.SetErr(&diagnostics)
			app.Root.SetArgs(args)
			app.Root.SetOut(io.Discard)
			if err := app.Execute(); err == nil {
				t.Fatal("contradictory digest passed")
			}
			legacy := mode == "-R" || mode == "both" || mode == "config"
			wantWarnings := 0
			if legacy {
				wantWarnings = 1
			}
			if strings.Count(diagnostics.String(), "deprecated:") != wantWarnings {
				t.Fatalf("unexpected diagnostic %s", diagnostics.String())
			}
			data, err := os.ReadFile(filepath.Join(out, "source.warc"))
			if err != nil {
				t.Fatal(err)
			}
			records := bytes.Split(data, []byte("WARC/1.1\r\n"))
			types := map[int]string{}
			for _, rec := range records {
				for id := 1; id <= 5; id++ {
					if bytes.Contains(rec, []byte(fmt.Sprintf("WARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>", id))) {
						if bytes.Contains(rec, []byte("WARC-Type: revisit")) {
							types[id] = "revisit"
						} else {
							types[id] = "full"
						}
						if id == 5 && (!bytes.Contains(rec, []byte("alteredpayload")) || !bytes.Contains(rec, declared)) {
							t.Fatal("contradictory label or body lost")
						}
					}
				}
			}
			second := "revisit"
			if mode == "default" {
				second = "full"
			}
			if len(types) != 5 || types[1] != "full" || types[2] != second || types[4] != "revisit" || types[5] != "full" {
				t.Fatal(types)
			}
		})
	}
}

func TestRedupeRestartsPublication(t *testing.T) {
	dir, output, work := t.TempDir(), t.TempDir(), t.TempDir()
	source := filepath.Join(dir, "source.warc")
	records := append(resourceBytes(1), bytes.Replace(resourceBytes(2), []byte("2022-01"), []byte("2023-01"), 1)...)
	if err := os.WriteFile(source, records, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_HOOK_DIR", dir)
	hook := testhook.Executable(t, "second-close")
	args := []string{"redupe", "--index-dir", work, "--output-dir", output, "--close-output-file-hook", hook, "--manifest", source}
	if err := executeCaptureCommand(t, append(args, "--audit", "--verify-payloads")...); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("expected second period publication failure")
	}
	manifest := filepath.Join(output, "2022", "manifest.jsonl")
	before, err := os.Stat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(output, "2023")); !os.IsNotExist(err) {
		t.Fatal("second period published", err)
	}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(manifest)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("completed period replaced", err)
	}
	if _, err := os.Stat(filepath.Join(output, "2023", "completion.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal(err)
	}
}

func TestFullStdoutFailsCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /dev/full")
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = full
	defer func() { os.Stdout = stdout; testcheck.Close(t, full) }()
	for _, command := range []string{"cat", "ls"} {
		for _, keepGoing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/continue=%t", command, keepGoing), func(t *testing.T) {
				err := executeCaptureCommand(t, command, fmt.Sprintf("--continue-on-error=%t", keepGoing), "../testdata/warc/single-record.warc")
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatalf("expected ENOSPC, got %v", err)
				}
			})
		}
	}
}

func TestStandaloneIndexConversionAndImport(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.cdxj")
	row := `post-key 20250102030405 {"url":"https://example.org/","method":"POST","requestBody":"q=1","length":40,"offset":2,"filename":"test.warc","orig.length":77,"orig.offset":8,"orig.filename":"donor.warc","extension":"private"}`
	if err := os.WriteFile(input, []byte(row+"\n"+row), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked.cdxj")
	if err := os.Symlink(input, link); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"cdx11", "cdx14"} {
		out := filepath.Join(dir, format+".cdx.gz")
		if err := executeCaptureCommand(t, "index", "--symlinks", "--index-format", format, "--index-file", out, link); err != nil {
			t.Fatal(err)
		}
		back := filepath.Join(dir, "converted.cdxj")
		if err := executeCaptureCommand(t, "index", "--index-file", back, out); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(back)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(data, []byte("post-key ")) || bytes.Count(data, []byte("\n")) != 1 || bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte("donor.warc")) != (format == "cdx14") {
			t.Fatalf("%s: %s", format, data)
		}
		dbDir := filepath.Join(dir, format+"-db")
		if err := executeCaptureCommand(t, "index", "--index-format", "badger", "--index-dir", dbDir, out); err != nil {
			t.Fatal(err)
		}
		db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dbDir, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var exported bytes.Buffer
		err = db.Export(t.Context(), &exported)
		testcheck.Close(t, db)
		if err != nil || !db.IndexOnly() || !strings.Contains(exported.String(), "test.warc") {
			t.Fatal(exported.String(), err)
		}
	}
	target := filepath.Join(dir, "cdx11.cdx.gz")
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte(row+"\nmalformed"), 0600); err != nil {
		t.Fatal(err)
	}
	err = executeCaptureCommand(t, "index", "--index-format", "cdx11", "--index-file", target, input)
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatal(err)
	}
	after, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("previous output lost", err)
	}
	if err := executeCaptureCommand(t, "index", "--index-file", input, input); err == nil || !strings.Contains(err.Error(), "aliases") {
		t.Fatal(err)
	}
}

func TestLegacyIndexFromArchives(t *testing.T) {
	dir := t.TempDir()
	raw := resourceBytes(1)
	for _, tc := range []struct {
		name string
		data []byte
	}{{"capture.warc", raw}, {"capture.wacz", zipWithMembers(t, map[string][]byte{"archive/capture.warc": raw})}} {
		path := filepath.Join(dir, tc.name)
		if err := os.WriteFile(path, tc.data, 0600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out.cdx")
		if err := executeCaptureCommand(t, "index", "--index-format", "cdx14", "--index-file", out, path); err != nil {
			t.Fatal(err)
		}
		row, err := os.ReadFile(out)
		cols := strings.Fields(string(row))
		if err != nil || len(cols) != 14 || !strings.HasSuffix(cols[10], "capture.warc") {
			t.Fatal(string(row), err)
		}
	}
}

func TestLegacyRedirectRevisit(t *testing.T) {
	d := t.TempDir()
	input := filepath.Join(d, "in.warc")
	block := "HTTP/1.1 302 Found\r\nLocation: https://example.org/new\r\n\r\n"
	raw := fmt.Sprintf("WARC/1.1\r\nWARC-Type: revisit\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-000000000000>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/\r\nWARC-Profile: http://netpreserve.org/warc/1.1/revisit/identical-payload-digest\r\nWARC-Payload-Digest: sha1:VL2MMHO4YXUKFWV63YHTWSBM3GXKSQ2N\r\nWARC-Refers-To-Target-URI: https://example.org/original\r\nWARC-Refers-To-Date: 2021-01-01T00:00:00Z\r\nContent-Type: application/http; msgtype=response\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", len(block), block)
	if e := os.WriteFile(input, []byte(raw), 0600); e != nil {
		t.Fatal(e)
	}

	out := filepath.Join(d, "red.cdx")
	if e := executeCaptureCommand(t, "index", "--index-format", "cdx14", "--index-file", out, input); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(out)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(b), "https://example.org/new") {
		t.Fatal(string(b))
	}
}

func TestStandaloneImportCloseHookControlsPublication(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(t.TempDir(), "input.cdx")
	const row = "producer-key 20250102030405 https://example.org/ text/html 200 - - - 40 2 test.warc"
	if err := os.WriteFile(input, []byte(row), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"index", "--index-format", "badger", "--index-dir", dir, input}
	err := executeCaptureCommand(t, append(args, "--close-input-file-hook", rejectingHook(t))...)
	if err == nil || !strings.Contains(err.Error(), hookRejection) {
		t.Fatalf("expected rejecting hook: %v", err)
	}
	export := func() string {
		t.Helper()
		db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dir, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, db)
		var buf bytes.Buffer
		if err := db.Export(t.Context(), &buf); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if got := export(); got != "" {
		t.Fatalf("published rejected import: %s", got)
	}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	if got := export(); !strings.Contains(got, "test.warc") {
		t.Fatalf("missing capture on retry: %s", got)
	}
}

func TestStandaloneImportWideRows(t *testing.T) {
	input := filepath.Join(t.TempDir(), "wide.cdx")
	url := "https://example.org/" + strings.Repeat("x", 600000)
	const fields = " text/html 200 - - - 40 2 test.warc\n"
	row := url + " 20250102030405 " + url + fields
	row += "small 20250102030405 https://example.org/small" + fields
	if err := os.WriteFile(input, []byte(row), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		policy string
		want   int
	}{{"preserve", 2}, {"skip", 1}, {"error", 0}} {
		t.Run(tc.policy, func(t *testing.T) {
			dir := t.TempDir()
			err := executeCaptureCommand(t, "index", "--index-format", "badger", "--index-dir", dir, "--long-url-keys", tc.policy, input)
			if tc.policy == "error" {
				if err == nil || !strings.Contains(err.Error(), "URL key exceeds") {
					t.Fatalf("expected key policy error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: dir, ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, db)
			count := 0
			err = db.Scan(t.Context(), "", "", func(*cdx.Capture) error { count++; return nil })
			if err != nil || count != tc.want {
				t.Fatalf("got %d rows, want %d: %v", count, tc.want, err)
			}
		})
	}
}

func TestDedupPreservesUnparsedHTTP(t *testing.T) {
	for _, kind := range []string{"response", "resource"} {
		for _, add := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/add=%t", kind, add), func(t *testing.T) {
				payload := strings.Repeat("payload", 500)
				hash := sha1.Sum([]byte(payload))
				digest := "sha1:" + base32.StdEncoding.EncodeToString(hash[:])
				bad := "HTTP/1.1 invalid\r\nX-Capture: retained\r\n\r\n" + payload
				good := "HTTP/1.1 200 OK\r\n\r\n" + payload
				blocks := []string{bad, good, bad, bad, good}
				var input strings.Builder
				var ids []string
				for i, block := range blocks {
					id := fmt.Sprintf("urn:uuid:20add669-b781-4c66-977c-%012d", i)
					ids = append(ids, id)
					fmt.Fprintf(&input, "WARC/1.1\r\nWARC-Type: %s\r\nWARC-Record-ID: <%s>\r\nWARC-Date: 2021-01-02T03:04:05Z\r\nWARC-Target-URI: https://example.org/%d\r\n", kind, id, i)
					if i != 3 {
						fmt.Fprintf(&input, "WARC-Payload-Digest: %s\r\n", digest)
					}
					fmt.Fprintf(&input, "Content-Type: application/http; msgtype=response\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", len(block), block)
				}
				path := filepath.Join(t.TempDir(), "mixed.warc")
				if err := os.WriteFile(path, []byte(input.String()), 0600); err != nil {
					t.Fatal(err)
				}
				out := t.TempDir()
				args := []string{"dedup", "--one-to-one", "--compress=false", "--min-size-gain=0", "--index-dir", t.TempDir(), "--output-dir", out, "--min-disk-free=0", "--min-index-disk-free=0", path}
				if add {
					args = append(args, "--add-missing-digests")
				}
				if err := executeCaptureCommand(t, args...); err != nil {
					t.Fatal(err)
				}
				r, err := gowarc.Open(filepath.Join(out, "mixed.warc"), gowarc.ReaderConfig{})
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, r)
				i := 0
				for rec, err := range r.Records() {
					if err != nil {
						t.Fatal(err)
					}
					w := rec.WarcRecord
					if w.Type() != gowarc.Warcinfo {
						if i >= len(ids) || w.RecordId() != ids[i] {
							t.Fatalf("unexpected record %s", w.RecordId())
						}
						if i == 4 {
							if w.Type() != gowarc.Revisit || w.WarcHeader().GetId(gowarc.WarcRefersTo) != ids[1] {
								t.Fatal("expected revisit to valid donor")
							}
						} else {
							if w.Type().String() != kind {
								t.Fatal(w.Type())
							}
							raw, err := w.Block().RawBytes()
							if err != nil {
								t.Fatal(err)
							}
							b, err := io.ReadAll(raw)
							if err != nil || string(b) != blocks[i] {
								t.Fatalf("block %d changed: %v", i, err)
							}
							want := digest
							if i == 3 {
								want = ""
							}
							if got := w.WarcHeader().Get(gowarc.WarcPayloadDigest); got != want {
								t.Fatalf("digest %q, want %q", got, want)
							}
						}
						i++
					}
					if err := rec.Close(); err != nil {
						t.Fatal(err)
					}
				}
				if i != len(ids) {
					t.Fatalf("read %d captures", i)
				}
				reportPath := filepath.Join(t.TempDir(), "audit.json")
				if err := executeCaptureCommand(t, "audit", "--verify-payloads", "--report", reportPath, out); err == nil {
					t.Fatal("expected malformed records to produce findings")
				}
				data, err := os.ReadFile(reportPath)
				if err != nil {
					t.Fatal(err)
				}
				var report struct {
					Summary struct {
						Complete bool           `json:"scanComplete"`
						Counts   map[string]int `json:"counts"`
					} `json:"summary"`
				}
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatal(err)
				}
				if !report.Summary.Complete || report.Summary.Counts["invalid-record"] != 3 || report.Summary.Counts["output-consistent"] != 1 {
					t.Fatal(string(data))
				}
			})
		}
	}
}

func TestLegacyRequestConversion(t *testing.T) {
	for _, format := range []string{"cdx11", "cdx14"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "in.cdx"), filepath.Join(dir, "out.cdxj")
			var rows strings.Builder
			for i, method := range []string{"post", "put", "get"} {
				url := "https://example.org/"
				key := "org,example)/?__wb_method=" + method + "&x=1"
				if method == "get" {
					url += "?__wb_method=post"
					key = "org,example)/?__wb_method=post"
				}
				fmt.Fprintf(&rows, "%s 20220101000000 %s text/plain 200 - - - 12 %d a.warc", key, url, i)
				if format == "cdx14" {
					rows.WriteString(" 3 4 donor.warc")
				}
				rows.WriteByte('\n')
			}
			if err := os.WriteFile(src, []byte(rows.String()), 0600); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, "index", "--index-file", dst, src); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			importRows := func(input string) string {
				db, err := cdxstore.Open(t.Context(), cdxstore.Options{Format: "badger", Dir: t.TempDir(), IndexOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, db)
				if _, err := db.Upload(t.Context(), strings.NewReader(input), cdxstore.UploadOptions{}); err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				if err := db.Export(t.Context(), &out); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			want := importRows(rows.String())
			if got := importRows(string(data)); got != want || strings.Count(got, `"requestBody":"x=1"`) != 2 || strings.Count(got, `"method"`) != 2 || (format == "cdx14" && strings.Count(got, "donor.warc") != 3) {
				t.Fatalf("converted import:\n%s\ndirect import:\n%s", got, want)
			}
			invalid := rows.String() + strings.Replace(strings.Split(rows.String(), "\n")[0], "&x=1", "&__wb_method=put", 1)
			if err := os.WriteFile(src, []byte(invalid), 0600); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, "index", "--index-file", filepath.Join(dir, "bad.cdxj"), src); err == nil || !strings.Contains(err.Error(), "line 4") {
				t.Fatalf("ambiguous marker: %v", err)
			}
		})
	}
}

func TestDedupMalformedChunkMissingDigest(t *testing.T) {
	for _, mode := range []string{"--add-missing-digests", "-R"} {
		t.Run(mode, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "source.warc")
			out := t.TempDir()
			header := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
			bad := header + "5\r\nab"
			var input strings.Builder
			for i, block := range []string{bad, header + "0\r\n\r\n"} {
				fmt.Fprintf(&input, "WARC/1.1\r\nWARC-Type: response\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/%d\r\nContent-Type: application/http; msgtype=response\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", i, i, len(block), block)
			}
			if err := os.WriteFile(src, []byte(input.String()), 0600); err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(t.TempDir(), "dedup.log")
			err := executeCaptureCommand(t, "dedup", mode, "--log-file", logPath, "--one-to-one", "--compress=false", "--index-dir", t.TempDir(), "--output-dir", out, src)
			data, readErr := os.ReadFile(filepath.Join(out, "source.warc"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			recs := strings.Split(string(data), "WARC-Type: response\r\n")
			if len(recs) != 3 || !strings.Contains(recs[1], bad+"\r\n\r\n") || strings.Contains(recs[1], "WARC-Payload-Digest:") || strings.Contains(recs[1], "WARC-Block-Digest:") || !strings.Contains(recs[2], fmt.Sprintf("WARC-Payload-Digest: sha256:%x", sha256.Sum256(nil))) {
				t.Fatalf("unexpected output: %s", data)
			}
			log, logErr := os.ReadFile(logPath)
			if logErr != nil {
				t.Fatal(logErr)
			}
			if bytes.Count(log, []byte("retained raw block")) != 1 || bytes.Contains(log, []byte("Validation error")) {
				t.Fatalf("raw pass-through diagnostics: %s", log)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestServeRejectsUnusedZipnumDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalogue")
	err := executeCaptureCommand(t, "serve", "--index-dir", dir, "--zipnum-dir", t.TempDir(), "--address", "invalid-address")
	if err == nil || !strings.Contains(err.Error(), "zipnum-dir") {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("catalogue stat: %v", err)
	}
}

func TestValidationCheckpointRejectsChangedSource(t *testing.T) {
	input := filepath.Join(t.TempDir(), "input.warc")
	if err := os.WriteFile(input, resourceBytes(1), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"validate", "--keep-index", "--index-dir", t.TempDir(), input}
	if err := executeCaptureCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte("truncated archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := executeCaptureCommand(t, args...); err == nil {
		t.Fatal("validation accepted the changed file")
	}
}

func TestValidationModesConflict(t *testing.T) {
	for _, env := range []bool{false, true} {
		args := []string{"validate", "--strict", "../testdata/warc/single-record.warc"}
		if env {
			t.Setenv("WARC_LENIENT", "true")
		} else {
			args = append(args, "--lenient")
		}
		if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("lenient from environment=%v: %v", env, err)
		}
	}
}

func TestRedupeIdentity(t *testing.T) {
	dir := t.TempDir()
	mixed := append(resourceBytes(1), bytes.Replace(resourceBytes(2), []byte("2022-01"), []byte("2023-01"), 1)...)
	if err := os.WriteFile(filepath.Join(dir, "batch.warc"), append(mixed, resourceBytes(3)...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "second.warc"), resourceBytes(4), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--one-to-one", "--name-generator=identity"} {
		t.Run(mode, func(t *testing.T) {
			out := t.TempDir()
			compress := mode == "--one-to-one"
			args := []string{"redupe", "--index-dir", t.TempDir(), "--output-dir", out, "--prefix=p-", "--verify-payloads", "--manifest", "--concurrency=2", fmt.Sprintf("--compress=%t", compress), dir, mode}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"2022/p-batch.warc": "13", "2023/p-batch.warc": "2", "2022/p-second.warc": "4"} {
				if compress {
					name += ".gz"
				}
				r, err := gowarc.Open(filepath.Join(out, name), gowarc.ReaderConfig{})
				if err != nil {
					t.Fatal(err)
				}
				defer testcheck.Close(t, r)
				var infoID, got string
				for rec, err := range r.Records() {
					if err != nil {
						t.Fatal(err)
					}
					defer testcheck.Close(t, rec)
					h := rec.WarcRecord.WarcHeader()
					if infoID == "" {
						if rec.WarcRecord.Type() != gowarc.Warcinfo || h.Get(gowarc.WarcFilename) != filepath.Base(name) {
							t.Fatalf("wrong warcinfo for %s", name)
						}
						infoID = rec.WarcRecord.RecordId()
						continue
					}
					if h.GetId(gowarc.WarcWarcinfoID) != infoID {
						t.Fatalf("wrong warcinfo link for %s", name)
					}
					got += strings.TrimPrefix(h.Get(gowarc.WarcTargetURI), "https://example.org/")
				}
				if got != want {
					t.Fatalf("%s got %q want %q", name, got, want)
				}
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatal(err)
			}
			if err := executeCaptureCommand(t, append(args[:len(args)-1], "--concurrent-writers=1", "--file-size=0")...); err == nil {
				t.Fatal("shared writer reused identity output")
			}
		})
	}
}

func TestRedupeIdentityCollision(t *testing.T) {
	out := t.TempDir()
	args := []string{"redupe", "--one-to-one", "--output-dir", out, "--index-dir", t.TempDir()}
	for i := range 2 {
		path := filepath.Join(t.TempDir(), "same.warc")
		if err := os.WriteFile(path, resourceBytes(i), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	if err := executeCaptureCommand(t, append(args, "--audit")...); err == nil || !strings.Contains(err.Error(), "filename collision") {
		t.Fatalf("preview missed filename collision: %v", err)
	}
	if err := executeCaptureCommand(t, args...); err == nil || !strings.Contains(err.Error(), "same.warc") {
		t.Fatalf("expected filename collision, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "2022")); !os.IsNotExist(err) {
		t.Fatalf("published conflicting outputs: %v", err)
	}
}

func TestRedupeIdentityAliasHooks(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.warc", "b.warc"} {
		if err := os.WriteFile(filepath.Join(dir, name), resourceBytes(1), 0600); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(t.TempDir(), "hooks")
	t.Setenv("HOOK_LOG", log)
	hook := testhook.Executable(t, "log-output")
	if err := executeCaptureCommand(t, "redupe", "--one-to-one", "--output-dir", out, "--index-dir", t.TempDir(), "--open-output-file-hook", hook, "--close-output-file-hook", hook, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.warc", "b.warc"} {
		for _, kind := range []string{"OpenOutputFile", "CloseOutputFile"} {
			if strings.Count(string(data), kind+" "+filepath.Join(dir, name)+"\n") != 1 {
				t.Fatalf("unexpected hook calls: %s", data)
			}
		}
	}
	r, err := gowarc.Open(filepath.Join(out, "2022", "b.warc.gz"), gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, r)
	info, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, info)
	if info.WarcRecord.Type() != gowarc.Warcinfo {
		t.Fatal("missing warcinfo")
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected only warcinfo in alias file, got %v", err)
	}
}

func TestRedupeAnchoredPreviewAndRewrite(t *testing.T) {
	for _, tc := range []struct{ spec, anchor, boundary, first, second string }{
		{"P3M", "2020-02-01", "2022-02-01T00:00:00", "2021-11", "2022-02"},
		{"PT1H30M", "2022-01-01T00:15:00", "2022-01-01T00:15:00", "2021-12-31T224500", "2022-01-01T001500"},
		{"P1MT1H", "2022-01-01T00:00:00", "2022-02-01T01:00:00", "2022-01-01T000000", "2022-02-01T010000"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "batch.warc")
			boundary := bytes.Replace(resourceBytes(2), []byte("2022-01-01T00:00:00"), []byte(tc.boundary), 1)
			if err := os.WriteFile(input, append(resourceBytes(1), boundary...), 0600); err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			args := []string{"redupe", "--interval", tc.spec, "--anchor", tc.anchor, "--one-to-one", "--output-dir", out, "--index-dir", t.TempDir(), input}
			for _, audit := range []bool{true, false} {
				path := filepath.Join(t.TempDir(), "report.json")
				if err := executeCaptureCommand(t, append(args, fmt.Sprintf("--audit=%t", audit), "--report", path)...); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report redupe.Report
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatal(err)
				}
				if report.Configuration.Interval != tc.spec || report.Configuration.Anchor != tc.anchor || len(report.Periods) != 2 {
					t.Fatalf("unexpected report: %s", data)
				}
				for _, period := range []string{tc.first, tc.second} {
					if p := report.Periods[period]; p == nil || p.Selected != 1 || p.Completed == audit {
						t.Fatalf("unexpected %s report: %+v", period, p)
					}
					if !audit {
						if _, err := os.Stat(filepath.Join(out, period, "batch.warc.gz")); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if err := executeCaptureCommand(t, args...); err != nil {
				t.Fatalf("restart: %v", err)
			}
		})
	}
}

func TestRemovedFTPInput(t *testing.T) {
	for _, root := range []string{"ftp://user:secret@example.org", "ftp+account://secret@example.org"} {
		err := executeCaptureCommand(t, "ls", "--input-file", root, "input.warc")
		if err == nil || !strings.Contains(err.Error(), "unsupported filesystem") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unexpected input error: %v", err)
		}
	}
	if err := executeCaptureCommand(t, "ls", "--ftp-pool-size=1"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("expected unknown flag, got %v", err)
	}
}

func TestRepairFlagRegistration(t *testing.T) {
	root := newTestApplication().Root
	for _, name := range []string{"dedup", "convert warc", "repair"} {
		command, _, err := root.Find(strings.Fields(name))
		if err != nil {
			t.Fatal(err)
		}
		flags := command.Flags()
		standalone := name == "repair"
		if (flags.Lookup("only") != nil) != standalone {
			t.Errorf("%s: unexpected --only registration", name)
		}
		repair := flags.Lookup("repair")
		if (repair == nil) != standalone || flags.ShorthandLookup("R") != repair {
			t.Errorf("%s: unexpected --repair/-R registration", name)
		}
	}
}

func TestConversionRepairWarnings(t *testing.T) {
	for _, tc := range []struct {
		command  string
		env      string
		warnings int
	}{
		{"convert warc --repair", "false", 1},
		{"convert warc", "true", 1},
		{"convert warc --repair=false", "true", 0},
		{"repair", "true", 0},
	} {
		t.Run(tc.command, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			t.Setenv("WARC_REPAIR", tc.env)
			app := newTestApplication()
			var diagnostics bytes.Buffer
			app.Root.SetErr(&diagnostics)
			app.Root.SetArgs(append(strings.Fields(tc.command), "--output-dir", t.TempDir(), "--min-disk-free=0", "../testdata/warc/single-record.warc"))
			if err := app.Execute(); err != nil {
				t.Fatal(err)
			}
			if strings.Count(diagnostics.String(), "deprecated:") != tc.warnings {
				t.Fatalf("unexpected diagnostics %s", diagnostics.String())
			}
		})
	}
}
