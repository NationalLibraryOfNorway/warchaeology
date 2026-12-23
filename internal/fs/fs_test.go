// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package fs

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/gzip"
	"github.com/spf13/afero"
)

func archiveBytes(t *testing.T, kind string) []byte {
	t.Helper()
	var b bytes.Buffer
	if kind == "zip" {
		w := zip.NewWriter(&b)
		f, err := w.Create("implicit/record.warc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, "content"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		var dst io.Writer = &b
		var gz *gzip.Writer
		if kind == "tgz" {
			gz = gzip.NewWriter(&b)
			dst = gz
		}
		w := tar.NewWriter(dst)
		if err := w.WriteHeader(&tar.Header{Name: "implicit/record.warc", Size: 7, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, "content"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if gz != nil {
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	return b.Bytes()
}

func TestLiteralArchivePaths(t *testing.T) {
	for _, kind := range []string{"zip", "tar", "tgz"} {
		for _, base := range []string{"relative", "/absolute", "percent%zz%2F", "hash#fragment", "query?value", "plus+space name", "Unicode-å", `C:\archive`, "C://archive"} {
			t.Run(kind+"/"+base, func(t *testing.T) {
				fs := afero.NewMemMapFs()
				name := base + "." + kind
				if err := fs.MkdirAll("C:", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := afero.WriteFile(fs, name, archiveBytes(t, kind), 0o644); err != nil {
					t.Fatal(err)
				}
				mounted, err := ResolveFilesystem(fs, name)
				if err != nil {
					t.Fatal(err)
				}
				if c, ok := mounted.(io.Closer); ok {
					t.Cleanup(func() {
						if err := c.Close(); err != nil {
							t.Error(err)
						}
					})
				}
				// Reads must not share a cursor, including simultaneous reads.
				var wg sync.WaitGroup
				for range 4 {
					wg.Go(func() {
						data, err := afero.ReadFile(mounted, "/implicit/record.warc")
						if err != nil || string(data) != "content" {
							t.Errorf("read = %q, %v", data, err)
						}
					})
				}
				wg.Wait()
				entries, err := afero.ReadDir(mounted, "/")
				if err != nil || len(entries) != 1 || !entries[0].IsDir() {
					t.Fatalf("root = %v, %v", entries, err)
				}
				if _, err := mounted.Create("/write"); err == nil {
					t.Fatal("mount must be read-only")
				}
			})
		}
	}
}

type trackingFS struct {
	afero.Fs

	opened, closed int
}
type trackingFile struct {
	afero.File

	owner *trackingFS
}

func (f *trackingFS) Open(name string) (afero.File, error) {
	file, err := f.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	f.opened++
	return &trackingFile{File: file, owner: f}, nil
}
func (f *trackingFile) Close() error { f.owner.closed++; return f.File.Close() }

func TestMountFailuresAndOwnership(t *testing.T) {
	for _, kind := range []string{"zip", "tar", "tgz"} {
		for _, bad := range []bool{false, true} {
			t.Run(kind+map[bool]string{true: "/bad", false: "/good"}[bad], func(t *testing.T) {
				fs := &trackingFS{Fs: afero.NewMemMapFs()}
				data := archiveBytes(t, kind)
				if bad {
					if kind == "tar" {
						data = data[:514]
					} else {
						data = data[:len(data)/3]
					}
				}
				if err := afero.WriteFile(fs.Fs, "a."+kind, data, 0o644); err != nil {
					t.Fatal(err)
				}
				mounted, err := ResolveFilesystem(fs, "a."+kind)
				if bad && err == nil {
					t.Fatal("corrupt archive accepted")
				}
				if !bad && err != nil {
					t.Fatal(err)
				}
				if !bad && kind == "zip" {
					if fs.closed != 0 {
						t.Fatal("backing file closed before consumer")
					}
					c := mounted.(io.Closer)
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
				}
				if fs.opened != 1 || fs.closed != 1 {
					t.Fatalf("open/close = %d/%d", fs.opened, fs.closed)
				}
			})
		}
	}
}

type literalArchiveFS struct {
	afero.Fs
	name string
}

func (f literalArchiveFS) Open(name string) (afero.File, error) {
	if name != f.name {
		return nil, fmt.Errorf("opened %q, want literal name %q", name, f.name)
	}
	return f.Fs.Open("fixture")
}

func TestLiteralArchivePrefixes(t *testing.T) {
	for _, kind := range []string{"zip", "tar", "tgz"} {
		for _, name := range []string{
			"archive.data", "/absolute.data", "space name.data",
			"percent%20%2F%zz.data", "query?value#fragment.data",
			"user:password@archive:123", "plus+Unicode-å",
			"relative/archive.data", "C:/archive.data", `C:\archive.data`,
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				fs := literalArchiveFS{Fs: afero.NewMemMapFs(), name: name}
				if err := afero.WriteFile(fs.Fs, "fixture", archiveBytes(t, kind), 0o644); err != nil {
					t.Fatal(err)
				}
				mounted, err := ResolveFilesystem(fs, kind+"://"+name)
				if err != nil {
					t.Fatal(err)
				}
				if c, ok := mounted.(io.Closer); ok {
					t.Cleanup(func() {
						if err := c.Close(); err != nil {
							t.Error(err)
						}
					})
				}
				data, err := afero.ReadFile(mounted, "/implicit/record.warc")
				if err != nil || string(data) != "content" {
					t.Fatalf("read = %q, %v", data, err)
				}
			})
		}
	}
}

func TestTarPathConflicts(t *testing.T) {
	for _, tc := range []struct{ first, second, conflict string }{
		{"a.warc", "a.warc", "/a.warc"}, {"a.warc", "./a.warc", "/a.warc"},
		{"a", "a/b", "/a"}, {"a/b", "a", "/a"}, {"a/", "a", "/a"}, {"a", "a/", "/a"},
		{"a/", "./a/", ""}, {"a/b", "a/", ""}, {"a/c.warc", "b/c.warc", ""},
	} {
		for _, suffix := range []string{".tar", ".tar.gz"} {
			t.Run(tc.first+"+"+tc.second+suffix, func(t *testing.T) {
				var data bytes.Buffer
				var dst io.Writer = &data
				var gz *gzip.Writer
				if suffix == ".tar.gz" {
					gz = gzip.NewWriter(dst)
					dst = gz
				}
				writer := tar.NewWriter(dst)
				for _, name := range []string{tc.first, tc.second} {
					kind := byte(tar.TypeReg)
					if strings.HasSuffix(name, "/") {
						kind = tar.TypeDir
					}
					if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: kind, Mode: 0755}); err != nil {
						t.Fatal(err)
					}
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				if gz != nil {
					if err := gz.Close(); err != nil {
						t.Fatal(err)
					}
				}
				fs := afero.NewMemMapFs()
				archive := "batch" + suffix
				if err := afero.WriteFile(fs, archive, data.Bytes(), 0600); err != nil {
					t.Fatal(err)
				}
				mounted, err := ResolveFilesystem(fs, archive)
				if tc.conflict == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if mounted != nil || err == nil {
					t.Fatal("accepted conflicting archive")
				}
				for _, want := range []string{archive, tc.first, tc.second, tc.conflict} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("missing %q in %v", want, err)
					}
				}
			})
		}
	}
}
