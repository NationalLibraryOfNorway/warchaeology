// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcwriterconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
)

// IdentitySet writes one file per input in a private staging directory.
// Deferred records may arrive after the original file has been closed.
// Callers serialize writes and publish the directory after Finish succeeds.
type IdentitySet struct {
	config  *WarcWriterConfig
	info    func(gowarc.WarcRecordBuilder) error
	files   map[uint64]*identityFile
	current *os.File
	writer  *gowarc.Writer
}

type identityFile struct {
	source, path, infoID string
	size                 int64
}

func (w *WarcWriterConfig) NewIdentitySet(info func(gowarc.WarcRecordBuilder) error) *IdentitySet {
	return &IdentitySet{config: w, info: info, files: make(map[uint64]*identityFile)}
}

// Release bounds open files and compression buffers independently of the
// number of inputs. The final output hook runs only after all retries.
func (s *IdentitySet) Release() error {
	if s.current == nil {
		return nil
	}
	err := errors.Join(s.writer.Close(), s.current.Close())
	s.writer = nil
	s.current = nil
	return err
}

// Start writes the file description once, including for an alias-only input.
func (s *IdentitySet) Start(ctx context.Context, id uint64, source string) error {
	if s.files[id] != nil {
		return nil
	}
	if err := s.Release(); err != nil {
		return err
	}
	w := s.config
	path := w.OneToOneOutputPath(source, time.Time{})
	if filepath.Dir(path) != w.OutDir {
		return fmt.Errorf("invalid identity output path %q", path)
	}
	if err := w.openOutputFileHook.WithSrcFileName(source).RunContext(ctx, path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return fmt.Errorf("create identity output for %s: %w", source, err)
	}
	if err := s.attach(f, 0); err != nil {
		return err
	}
	b := gowarc.NewRecordBuilder(gowarc.Warcinfo, gowarc.WithVersion(w.WarcVersion), gowarc.WithBufferTmpDir(w.options.TmpDir))
	b.AddWarcHeaderTime(gowarc.WarcDate, time.Now())
	b.AddWarcHeader(gowarc.WarcFilename, filepath.Base(path))
	b.AddWarcHeader(gowarc.ContentType, gowarc.ApplicationWarcFields)
	if err := s.info(b); err != nil {
		return errors.Join(err, b.Close())
	}
	info, _, err := b.Build()
	if err != nil {
		return err
	}
	entry := &identityFile{source: source, path: path, infoID: info.RecordId()}
	s.files[id] = entry
	_, err = s.appendRecord(entry, info)
	return errors.Join(err, info.Close())
}

func (s *IdentitySet) Write(id uint64, wr gowarc.WarcRecord) (string, int64, error) {
	entry := s.files[id]
	if entry == nil {
		return "", 0, errors.New("missing source for identity output")
	}
	if s.current == nil || s.current.Name() != entry.path {
		if err := s.Release(); err != nil {
			return "", 0, err
		}
		f, err := os.OpenFile(entry.path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return "", 0, err
		}
		// O_APPEND writes at EOF. Check it still matches the last completed record.
		info, err := f.Stat()
		if err != nil {
			return "", 0, errors.Join(err, f.Close())
		}
		if info.Size() != entry.size {
			return "", 0, errors.Join(fmt.Errorf("identity output %s changed size from %d to %d", entry.path, entry.size, info.Size()), f.Close())
		}
		if err := s.attach(f, entry.size); err != nil {
			return "", 0, err
		}
	}
	wr.WarcHeader().SetId(gowarc.WarcWarcinfoID, entry.infoID)
	offset, err := s.appendRecord(entry, wr)
	if err != nil {
		return "", 0, err
	}
	return filepath.Base(entry.path), offset, nil
}

func (s *IdentitySet) attach(f *os.File, offset int64) error {
	cfg := gowarc.WriterConfig{Offset: offset}
	if s.config.compressed {
		cfg.Compression = gowarc.Gzip
		cfg.Level = &s.config.options.CompressionLevel
	}
	w, err := gowarc.NewWriter(f, cfg)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	s.current, s.writer = f, w
	return nil
}

func (s *IdentitySet) appendRecord(entry *identityFile, record gowarc.WarcRecord) (int64, error) {
	result, err := s.writer.Write(record)
	if err != nil {
		return 0, err
	}
	offset, size, ok := result.Position.PhysicalRange()
	if !ok || offset != entry.size || size <= 0 {
		return 0, errors.New("invalid identity output position")
	}
	if s.config.Flush {
		if err := s.current.Sync(); err != nil {
			return 0, err
		}
	}
	entry.size = offset + size
	return offset, nil
}

func (s *IdentitySet) Finish(ctx context.Context) error {
	if err := s.Release(); err != nil {
		return err
	}
	for _, entry := range s.files {
		if err := s.config.closeOutputFileHook.WithSrcFileName(entry.source).RunContext(ctx, entry.path, entry.size, entry.infoID); err != nil {
			return err
		}
	}
	return nil
}
