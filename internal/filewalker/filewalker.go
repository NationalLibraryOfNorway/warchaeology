// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package filewalker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/nationallibraryofnorway/warchaeology/v5/internal/diskspace"
	archivefs "github.com/nationallibraryofnorway/warchaeology/v5/internal/fs"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/workerpool"
	"github.com/spf13/afero"
)

type FileWalker struct {
	// WaitForReaders drains queued member reads before an archive is unmounted.
	// A nil callback retains mounts until Close for callers that own deferred reads.
	WaitForReaders func()
	ArchiveHandler func(context.Context, afero.Fs, string) (bool, error)
	SourceRoot     string
	Recursive      bool
	FollowSymlinks bool
	Suffixes       []string
	ExplicitFile   func(string) bool // Additional files accepted when explicitly named.
	SkipDirectory  func(os.FileInfo) bool
	Fs             afero.Fs
	processedPaths StringSet
	closers        []io.Closer
	closed         bool
}

func WithRecursive(recursive bool) func(*FileWalker) {
	return func(w *FileWalker) {
		w.Recursive = recursive
	}
}

func WithFollowSymlinks(followSymlinks bool) func(*FileWalker) {
	return func(w *FileWalker) {
		w.FollowSymlinks = followSymlinks
	}
}

func WithSuffixes(suffixes []string) func(*FileWalker) {
	return func(w *FileWalker) {
		w.Suffixes = suffixes
	}
}

// WithFs transfers cleanup responsibility to the walker. Close releases the
// filesystem if it implements io.Closer.
func WithFs(fs afero.Fs) func(*FileWalker) {
	return func(w *FileWalker) {
		w.Fs = fs
		if c, ok := fs.(io.Closer); ok {
			w.closers = append(w.closers, c)
		}
	}
}

// Close releases mounts in reverse order after all asynchronous consumers finish.
func (fw *FileWalker) Close() error {
	if fw.closed {
		return nil
	}
	fw.closed = true
	var err error
	for _, v := range slices.Backward(fw.closers) {
		err = errors.Join(err, v.Close())
	}
	fw.closers = nil
	return err
}

func New(options ...func(*FileWalker)) *FileWalker {
	opts := &FileWalker{
		processedPaths: NewStringSet(),
	}
	for _, opt := range options {
		opt(opts)
	}
	return opts
}

func (fw *FileWalker) HasSuffix(path string) bool {
	if len(fw.Suffixes) == 0 {
		return true
	}
	for _, suffix := range fw.Suffixes {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// ProcessInputs waits for all started files and returns their processing errors.
func (fw *FileWalker) ProcessInputs(ctx context.Context, paths []string, concurrency int, keepGoing bool, handle func(context.Context, afero.Fs, string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool := workerpool.New(ctx, concurrency)
	fw.WaitForReaders = pool.Wait
	var mu sync.Mutex
	var failures []error
	walkErr := fw.WalkInputs(ctx, paths, keepGoing, func(fs afero.Fs, path string) error {
		return pool.Submit(func() {
			if err := handle(ctx, fs, path); err != nil {
				if !keepGoing || diskspace.Exhausted(err) {
					cancel()
				}
				slog.Error("Failed to process input", "path", path, "error", err)
				mu.Lock()
				failures = append(failures, fmt.Errorf("%s: %w", path, err))
				mu.Unlock()
			}
		})
	})
	if diskspace.Exhausted(walkErr) {
		cancel()
	}
	pool.CloseWait()
	return errors.Join(walkErr, errors.Join(failures...), ctx.Err())
}

// WalkInputs collects recoverable traversal failures while visiting remaining inputs.
func (fw *FileWalker) WalkInputs(ctx context.Context, paths []string, keepGoing bool, submit func(afero.Fs, string) error) error {
	var failures []error
	for _, root := range paths {
		err := fw.Walk(ctx, root, func(fs afero.Fs, path string, err error) error {
			if err == nil {
				return submit(fs, path)
			}
			if !keepGoing || ctx.Err() != nil || diskspace.Exhausted(err) {
				return err
			}
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
			return nil
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", root, err))
		}
		if ctx.Err() != nil || (err != nil && (!keepGoing || diskspace.Exhausted(err))) {
			break
		}
	}
	return errors.Join(failures...)
}

func (fw *FileWalker) Walk(ctx context.Context, path string, walkFn func(fs afero.Fs, path string, err error) error) error {
	if fw.closed {
		return os.ErrClosed
	}
	roots := []string(nil)
	if fw.SourceRoot != "" {
		roots = []string{fw.SourceRoot}
	}
	return fw.walkDir(ctx, fw.Fs, path, path, false, roots, make(map[string]bool), walkFn)
}

func (fw *FileWalker) walkDir(ctx context.Context, currentFs afero.Fs, root string, dirName string, mounted bool, roots []string, activeLinks map[string]bool, walkFn func(fs afero.Fs, path string, err error) error) error {
	walkImpl := func(walkFn filepath.WalkFunc) error {
		// Use the custom walk with path.Join (forward slashes) for virtual
		// filesystems (zip, tar, ftp) where entry names use forward slashes.
		// Use afero.Walk for OS filesystems to preserve symlink handling
		// via lstatIfPossible.
		if currentFs.Name() != "OsFs" {
			return Walk(currentFs, dirName, walkFn)
		}
		return afero.Walk(currentFs, dirName, walkFn)
	}
	return walkImpl(func(path string, info fs.FileInfo, err error) (walkErr error) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return walkFn(currentFs, path, err)
		}

		location, err := sourceLocation(&sourceFS{Fs: currentFs, roots: roots}, path)
		if err != nil {
			return walkFn(currentFs, path, err)
		}

		// Quoting preserves filename bytes and separates the mount chain from the member.
		logicalPath := fmt.Sprintf("%q:%q", location.Roots, location.Path)

		if info.IsDir() {
			if fw.SkipDirectory != nil && fw.SkipDirectory(info) {
				return filepath.SkipDir
			}
			// Visit explicit roots and all archive members even without --recursive.
			if root != path && !fw.Recursive && !mounted && currentFs.Name() != "zipfs" && currentFs.Name() != "tarfs" {
				return filepath.SkipDir
			}
			if fw.processedPaths.Contains(logicalPath) {
				return filepath.SkipDir
			}
			fw.processedPaths.Add(logicalPath)
			return nil
		}

		// Retain the explicitly supplied index name for suffix and format detection.
		explicit := root == path && !mounted && fw.ExplicitFile != nil && fw.ExplicitFile(path)
		if explicit && fw.FollowSymlinks && info.Mode()&fs.ModeSymlink != 0 {
			target, err := currentFs.Stat(path)
			if err != nil {
				return walkFn(currentFs, path, err)
			}
			if target.Mode().IsRegular() {
				info = target
			}
		}

		// handle symlink
		if !info.Mode().IsRegular() {
			if !fw.FollowSymlinks {
				return nil
			}
			linkReader, ok := currentFs.(afero.LinkReader)
			if !ok {
				return walkFn(currentFs, path, afero.ErrNoReadlink)
			}
			if activeLinks[logicalPath] {
				return walkFn(currentFs, path, errors.New("symbolic link cycle"))
			}
			activeLinks[logicalPath] = true
			defer delete(activeLinks, logicalPath)
			linkPath, err := linkReader.ReadlinkIfPossible(path)
			if err != nil {
				return walkFn(currentFs, path, err)
			}
			if !filepath.IsAbs(linkPath) {
				linkPath = filepath.Join(filepath.Dir(path), linkPath)
			}
			if root == path {
				return fw.walkDir(ctx, currentFs, linkPath, linkPath, mounted, roots, activeLinks, walkFn)
			}
			return fw.walkDir(ctx, currentFs, root, linkPath, mounted, roots, activeLinks, walkFn)
		}

		if fw.ArchiveHandler != nil {
			if fw.processedPaths.Contains(logicalPath) {
				return nil
			}
			handled, e := fw.ArchiveHandler(ctx, &sourceFS{Fs: currentFs, roots: roots}, path)
			if e != nil {
				return walkFn(currentFs, path, e)
			}
			if handled {
				fw.processedPaths.Add(logicalPath)
				return nil
			}
		}
		mountedFs, resolveErr := archivefs.ResolveFilesystem(currentFs, path)
		if resolveErr != nil {
			return walkFn(currentFs, path, resolveErr)
		}
		if mountedFs != currentFs {
			if c, ok := mountedFs.(io.Closer); ok {
				if fw.WaitForReaders == nil {
					fw.closers = append(fw.closers, c)
				} else {
					defer func() {
						fw.WaitForReaders()
						walkErr = errors.Join(walkErr, c.Close())
					}()
				}
			}
			return fw.walkDir(ctx, mountedFs, "/", "/", true, append(location.Roots, location.Path), activeLinks, walkFn)
		}

		// filter files by suffix
		if !fw.HasSuffix(path) && !explicit {
			return nil
		}
		// skip already processed files
		if fw.processedPaths.Contains(logicalPath) {
			return nil
		} else {
			fw.processedPaths.Add(logicalPath)
		}

		return walkFn(&sourceFS{Fs: currentFs, roots: roots}, path, nil)
	})
}

// Walk walks an afero.Fs using forward-slash path joining (path.Join)
// instead of OS-native separators (filepath.Join). This is needed because
// afero.Walk hardcodes filepath.Join, which produces backslash paths on Windows
// that don't match virtual filesystem conventions (zip, tar, etc.).
func Walk(fs afero.Fs, root string, walkFn filepath.WalkFunc) error {
	info, err := fs.Stat(root)
	if err != nil {
		return walkFn(root, nil, err)
	}
	return walk(fs, root, info, walkFn)
}

func readDirNames(afs afero.Fs, dirname string) ([]string, error) {
	f, err := afs.Open(dirname)
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

func walk(afs afero.Fs, name string, info os.FileInfo, walkFn filepath.WalkFunc) error {
	err := walkFn(name, info, nil)
	if err != nil {
		if info.IsDir() && err == filepath.SkipDir {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}

	names, err := readDirNames(afs, name)
	if err != nil {
		return walkFn(name, info, err)
	}

	for _, child := range names {
		childPath := path.Join(name, child)
		childInfo, err := afs.Stat(childPath)
		if err != nil {
			if err := walkFn(childPath, nil, err); err != nil && err != filepath.SkipDir {
				return err
			}
		} else {
			if err := walk(afs, childPath, childInfo, walkFn); err != nil {
				if !childInfo.IsDir() || err != filepath.SkipDir {
					return err
				}
			}
		}
	}
	return nil
}
