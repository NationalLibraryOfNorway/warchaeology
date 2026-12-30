// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package filewalker

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/spf13/afero"
)

// ErrSkipFile is returned by hooks to signal that the file should be skipped.
var ErrSkipFile = hooks.ErrSkipFile

type FileHandler func(fs afero.Fs, path string) (stat.Result, error)

// ValidateWithCheckpoint reuses validation results for the current source version.
func ValidateWithCheckpoint(ctx context.Context, fs afero.Fs, path string, preHook hooks.OpenInputFileHook, postHook hooks.CloseInputFileHook, fileIndex *index.FileIndex, fn FileHandler) (stat.Result, error) {
	if fileIndex == nil {
		return PrePostHookContext(ctx, fs, path, preHook, postHook, fn)
	}
	key, err := CheckpointKey(fs, path)
	if err != nil {
		return nil, err
	}
	version := SourceVersion(fs, path)
	if version != nil {
		result, err := fileIndex.GetVersionedFileStats(key, version)
		if err != nil {
			return nil, fmt.Errorf("failed to get file stats: %w", err)
		}
		if result != nil {
			return result, nil
		}
	}

	result, err := PrePostHookContext(ctx, fs, path, preHook, postHook, fn)
	if err == nil && version != nil && bytes.Equal(version, SourceVersion(fs, path)) {
		if err := fileIndex.SaveVersionedFileStats(key, result, version); err != nil {
			return result, fmt.Errorf("failed to save file stats: %w", err)
		}
	}
	return result, err
}

// SourceVersion encodes the locator and file and container metadata for a checkpoint.
func SourceVersion(fs afero.Fs, path string) []byte {
	info, err := fs.Stat(path)
	if err != nil {
		// The open hook may make the source available for validation.
		return nil
	}
	locator, err := SourceLocator(fs, path)
	if err != nil {
		return nil
	}
	var container *FileVersion
	version, present, err := ContainerVersion(locator)
	if err != nil {
		return nil
	}
	if present {
		container = &version
	}
	encoded, err := json.Marshal(struct {
		Locator   string
		File      FileVersion
		Container *FileVersion
	}{locator, VersionOf(info), container})
	if err != nil {
		return nil
	}
	return encoded
}

// PrePostHook wraps a function with calls to open and close input file hooks.
func PrePostHook(fs afero.Fs, path string, preHook hooks.OpenInputFileHook, postHook hooks.CloseInputFileHook, fn func(fs afero.Fs, path string) (stat.Result, error)) (stat.Result, error) {
	return PrePostHookContext(context.Background(), fs, path, preHook, postHook, fn)
}

func PrePostHookContext(ctx context.Context, fs afero.Fs, path string, preHook hooks.OpenInputFileHook, postHook hooks.CloseInputFileHook, fn func(fs afero.Fs, path string) (stat.Result, error)) (stat.Result, error) {
	if err := preHook.RunContext(ctx, path); err != nil {
		if errors.Is(err, ErrSkipFile) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to run open input file hook: %w", err)
	}

	result, resultErr := fn(fs, path)

	if err := postHook.RunContext(ctx, path, result, resultErr); err != nil {
		return result, errors.Join(resultErr, fmt.Errorf("failed to run close input file hook: %w", err))
	}

	return result, resultErr
}

func CheckpointKey(fs afero.Fs, path string) (string, error) {
	if f, ok := fs.(*sourceFS); ok && len(f.roots) > 0 {
		return SourceLocator(fs, path)
	}
	return path, nil
}
