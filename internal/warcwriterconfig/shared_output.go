// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcwriterconfig

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/publication"
)

type stagedWARC struct {
	name   string
	size   int64
	infoID string
}

type sharedOutputStage struct {
	dir   string
	mu    sync.Mutex
	files []stagedWARC
}

// PrepareOutput leaves one-to-one publication to WriterForInput. Shared
// writers publish only after all inputs finish, even without a checkpoint.
func (w *WarcWriterConfig) PrepareOutput(ctx context.Context, walker *filewalker.FileWalker) (func(bool) error, error) {
	if w.OneToOneWriter {
		return func(bool) error { return w.Close() }, nil
	}
	stage, finish, err := w.StageSharedOutput(ctx)
	if err != nil {
		return nil, err
	}
	previous := walker.SkipDirectory
	walker.SkipDirectory = func(info os.FileInfo) bool {
		return os.SameFile(stage, info) || previous != nil && previous(info)
	}
	return func(success bool) error {
		walker.SkipDirectory = previous
		return finish(success)
	}, nil
}

// StageSharedOutput keeps rotated files private until the run is ready to publish.
// Call the returned function once, after all workers have stopped.
func (w *WarcWriterConfig) StageSharedOutput(ctx context.Context) (os.FileInfo, func(bool) error, error) {
	dir, err := os.MkdirTemp(w.OutDir, ".conversion-")
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(dir))
	}
	stage := &sharedOutputStage{dir: dir}
	w.sharedStage = stage
	return info, func(success bool) (err error) {
		defer func() {
			w.sharedStage = nil
			err = errors.Join(err, os.RemoveAll(dir))
		}()
		if err = w.Close(); err != nil || !success {
			return err
		}
		return w.publishSharedOutput(ctx, stage)
	}, nil
}

func (w *WarcWriterConfig) openStagedOutput(ctx context.Context, stage *sharedOutputStage, name string) error {
	if w.options.OpenOutputFileHook == "" {
		return nil
	}
	dest, err := w.stagedDestination(stage, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0777); err != nil {
		return err
	}
	return w.openOutputFileHook.RunContext(ctx, dest)
}

func (w *WarcWriterConfig) stagedDestination(stage *sharedOutputStage, name string) (string, error) {
	rel, err := filepath.Rel(stage.dir, name)
	if err != nil {
		return "", err
	}
	if !filepath.IsLocal(rel) {
		return "", &os.PathError{Op: "publish", Path: name, Err: os.ErrInvalid}
	}
	return filepath.Join(w.OutDir, rel), nil
}

func (w *WarcWriterConfig) publishSharedOutput(ctx context.Context, stage *sharedOutputStage) (err error) {
	type publishedFile struct {
		path string
		info os.FileInfo
	}
	published := make([]publishedFile, 0, len(stage.files))
	defer func() {
		if err != nil {
			for _, file := range published {
				err = errors.Join(err, removePublished(file.path, file.info, publication.SyncDir))
			}
		}
	}()
	for _, file := range stage.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		dest, err := w.stagedDestination(stage, file.name)
		if err != nil {
			return err
		}
		info, err := os.Lstat(file.name)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0777); err != nil {
			return err
		}
		err = publishStaged(file.name, dest, w.OutDir, publication.SyncDir, func() error {
			return w.closeOutputFileHook.RunContext(ctx, dest, file.size, file.infoID)
		})
		if err != nil {
			return err
		}
		published = append(published, publishedFile{dest, info})
	}
	return ctx.Err()
}
