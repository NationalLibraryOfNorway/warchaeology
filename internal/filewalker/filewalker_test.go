// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package filewalker_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/spf13/afero"
)

var (
	testDir  = filepath.Join("testdata", "testdir")
	testDir2 = filepath.Join("testdata", "testdir2")
)

func TestWalkSkipsUnrelatedNonUTF8Filename(t *testing.T) {
	fs := afero.NewMemMapFs()
	for _, name := range []string{"/a-\xff.txt", "/z.warc"} {
		if err := afero.WriteFile(fs, name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	w := filewalker.New(filewalker.WithFs(fs), filewalker.WithSuffixes([]string{".warc"}))
	var got []string
	err := w.WalkInputs(t.Context(), []string{"/"}, false, func(_ afero.Fs, path string) error {
		got = append(got, path)
		return nil
	})
	if err != nil || !reflect.DeepEqual(got, []string{"/z.warc"}) {
		t.Fatalf("visited %v, error %v", got, err)
	}
}

func TestFilewalker_Walk(t *testing.T) {
	tests := []struct {
		name           string
		paths          []string
		suffixes       []string
		recursive      bool
		followSymlinks bool
		expected       []string
	}{
		{"non existing dir", []string{"aa"}, nil, true, false, nil},
		{"empty dir", []string{""}, nil, true, false, nil},
		{"no suffix", []string{testDir}, nil, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc")}},
		{"one suffix", []string{testDir}, []string{".aa"}, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa")}},
		{"two suffixes", []string{testDir}, []string{".aa", ".bb"}, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb")}},
		{"explicit child after parent", []string{testDir, filepath.Join(testDir, "subdir1")}, []string{".aa"}, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "subdir1", "f5.aa")}},
		{"follow symlinks", []string{testDir}, nil, false, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc")}},
		{"two dirs", []string{testDir, testDir2}, []string{}, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir2, "f6.aa")}},
		{"two dirs with symlinks", []string{testDir, testDir2}, nil, false, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir2, "f6.aa")}},
		{"file and dir", []string{testDir, filepath.Join(testDir, "f1.aa")}, []string{}, false, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc")}},
		{"file and dir with symlinks", []string{testDir, filepath.Join(testDir, "f1.aa")}, nil, false, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc")}},
		{"recursive no suffix", []string{testDir}, nil, true, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa")}},
		{"recursive one suffix", []string{testDir}, []string{".aa"}, true, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "subdir1/f5.aa")}},
		{"recursive two suffixes", []string{testDir}, []string{".aa", ".bb"}, true, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "subdir1/f5.aa")}},
		{"recursive follow symlinks", []string{testDir}, nil, true, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa"), filepath.Join(testDir2, "f6.aa")}},
		{"recursive two dirs", []string{testDir, testDir2}, []string{}, true, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa"), filepath.Join(testDir2, "f6.aa")}},
		{"recursive two dirs with symlinks", []string{testDir, testDir2}, nil, true, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa"), filepath.Join(testDir2, "f6.aa")}},
		{"recursive file and dir", []string{testDir, filepath.Join(testDir, "f1.aa")}, []string{}, true, false, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa")}},
		{"recursive file and dir with symlinks", []string{testDir, filepath.Join(testDir, "f1.aa")}, nil, true, true, []string{filepath.Join(testDir, "f1.aa"), filepath.Join(testDir, "f2.aa"), filepath.Join(testDir, "f3.bb"), filepath.Join(testDir, "f4.cc"), filepath.Join(testDir, "subdir1/f5.aa"), filepath.Join(testDir2, "f6.aa")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := filewalker.New(
				filewalker.WithFs(afero.NewOsFs()),
				filewalker.WithFollowSymlinks(tt.followSymlinks),
				filewalker.WithRecursive(tt.recursive),
				filewalker.WithSuffixes(tt.suffixes),
			)

			var got []string
			walkfunc := func(_ afero.Fs, path string, err error) error {
				if err != nil {
					return nil
				}
				got = append(got, path)
				return nil
			}

			for _, path := range tt.paths {
				err := f.Walk(context.Background(), path, walkfunc)
				if err != nil {
					t.Error(err)
				}
			}

			if !reflect.DeepEqual(tt.expected, got) {
				t.Errorf("paths = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestFilewalker_Walk_ResolvesWACZAsFilesystem(t *testing.T) {
	memfs := afero.NewMemMapFs()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("nested/record.txt")
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}

	if err := afero.WriteFile(memfs, "/sample.wacz", buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write wacz: %v", err)
	}

	fw := filewalker.New(
		filewalker.WithFs(memfs),
		filewalker.WithSuffixes([]string{".txt"}),
	)

	t.Cleanup(func() { _ = fw.Close() })
	var got []string
	err = fw.Walk(context.Background(), "/sample.wacz", func(wfs afero.Fs, path string, err error) error {
		if err != nil {
			return err
		}
		if _, readErr := afero.ReadFile(wfs, path); readErr != nil {
			return readErr
		}
		got = append(got, path)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk() error = %v", err)
	}

	if !reflect.DeepEqual([]string{"/nested/record.txt"}, got) {
		t.Errorf("paths = %v, want /nested/record.txt", got)
	}
}

func TestDiskQuotaStopsQueuedInputs(t *testing.T) {
	for _, workers := range []int{1, 2} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			fs := afero.NewMemMapFs()
			paths := []string{"/first.warc", "/second.warc", "/third.warc", "/fourth.warc"}
			for _, path := range paths {
				if err := afero.WriteFile(fs, path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			walker := filewalker.New(filewalker.WithFs(fs))
			started := make(chan struct{})
			err := walker.ProcessInputs(t.Context(), paths, workers, true, func(ctx context.Context, _ afero.Fs, path string) error {
				switch path {
				case paths[0]:
					if workers == 2 {
						select {
						case <-started:
						case <-time.After(5 * time.Second):
							return errors.New("second worker did not start")
						}
					}
					return &os.PathError{Op: "write", Path: "tmp-diskbuffer-test", Err: syscall.EDQUOT}
				case paths[1]:
					if workers == 2 {
						close(started)
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(5 * time.Second):
							return errors.New("active worker was not canceled")
						}
					}
				}
				t.Errorf("unexpected input %s", path)
				return nil
			})
			if !errors.Is(err, syscall.EDQUOT) || (workers == 2 && !errors.Is(err, context.Canceled)) {
				t.Fatalf("worker errors: %v", err)
			}
		})
	}
}

func TestWalkReportsSymlinkCycleAndContinues(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.warc")
	b := filepath.Join(dir, "b.warc")
	good := filepath.Join(dir, "good.warc")
	if err := os.Symlink(filepath.Base(b), a); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Base(a), b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(good, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	w := filewalker.New(filewalker.WithFs(afero.NewOsFs()), filewalker.WithFollowSymlinks(true))
	var visited []string
	err := w.WalkInputs(ctx, []string{a, good}, true, func(_ afero.Fs, path string) error {
		visited = append(visited, path)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link cycle") || !reflect.DeepEqual(visited, []string{good}) {
		t.Fatalf("visited %v, error %v", visited, err)
	}
}
