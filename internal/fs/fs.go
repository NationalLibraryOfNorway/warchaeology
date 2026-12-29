// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package fs

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/zipfs"
	"github.com/spf13/afero"
)

const (
	archiveTar = "tar"
	archiveTGZ = "tgz"
	archiveZIP = "zip"
)

var ErrUnsupportedFilesystem = errors.New("unsupported filesystem")
var schemeRegexp = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// SplitArchivePath separates a supported archive prefix from its literal path.
// A Windows drive letter is part of the path even when followed by two slashes.
func SplitArchivePath(name string) (prefix, path string, err error) {
	if !schemeRegexp.MatchString(name) || name[1] == ':' {
		return "", name, nil
	}
	scheme, path, _ := strings.Cut(name, "://")
	switch strings.ToLower(scheme) {
	case archiveTar, archiveTGZ, archiveZIP:
		return scheme + "://", path, nil
	default:
		return "", "", ErrUnsupportedFilesystem
	}
}

// ResolveFilesystem mounts an archive selected by prefix or file extension.
func ResolveFilesystem(fs afero.Fs, name string) (_ afero.Fs, resultErr error) {
	prefix, name, err := SplitArchivePath(name)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSuffix(prefix, "://"))
	if kind == "" {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".tar":
			kind = archiveTar
		case ".tgz":
			kind = archiveTGZ
		case ".wacz", ".zip":
			kind = archiveZIP
		case ".gz":
			if strings.HasSuffix(name, ".tar.gz") {
				kind = archiveTGZ
			}
		}
		if kind == "" {
			return fs, nil
		}
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	if kind == archiveZIP {
		info, err := f.Stat()
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		r, err := zip.NewReader(&lockedReaderAt{reader: f}, info.Size())
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		mount := zipfs.New
		if strings.EqualFold(filepath.Ext(name), ".wacz") {
			mount = zipfs.NewWACZ
		}
		mounted, err := mount(r)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		return &mountedFS{Fs: mounted, closer: f}, nil
	}
	defer func() { resultErr = errors.Join(resultErr, f.Close()) }()
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("archive %q: %w", name, resultErr)
		}
	}()
	if kind == archiveTGZ {
		r, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open gzip: %w", err)
		}
		defer func() { resultErr = errors.Join(resultErr, r.Close()) }()
		mounted, err := readTar(r)
		if err != nil {
			return nil, err
		}
		// tar EOF can precede the gzip trailer; verify it before accepting the mount.
		if _, err := io.Copy(io.Discard, r); err != nil {
			return nil, fmt.Errorf("read gzip trailer: %w", err)
		}
		return mounted, nil
	}
	return readTar(f)
}

// mountedFS owns the backing reader, which must outlive all queued consumers.
type mountedFS struct {
	afero.Fs

	closer io.Closer
	once   sync.Once
	err    error
}

func (f *mountedFS) Close() error { f.once.Do(func() { f.err = f.closer.Close() }); return f.err }

// afero.File implementations (including MemMapFs and nested archive files) do
// not all provide concurrent ReadAt, which archive/zip requires of its backing store.
type lockedReaderAt struct {
	mu     sync.Mutex
	reader io.ReaderAt
}

func (r *lockedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reader.ReadAt(p, off)
}
