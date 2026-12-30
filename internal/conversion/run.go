// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/index"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/stat"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/workerpool"
	"github.com/spf13/afero"
)

type RunOptions struct {
	ReadProfile string
	Walker      *filewalker.FileWalker
	Index       *index.FileIndex
	Writer      *warcwriterconfig.WarcWriterConfig
	Open        hooks.OpenInputFileHook
	Close       hooks.CloseInputFileHook
	Concurrency int
	MinimumFree bytesize.Size
	Continue    bool
	Publication PublicationPolicy
	outputErr   error
}

// PublicationPolicy governs completed files. Processing and I/O failures always block publication.
type PublicationPolicy int

const (
	RequireValidRecords PublicationPolicy = iota
	PublishWithRecordErrors
)

func (o RunOptions) publishable(r stat.Result) bool {
	if o.Publication == PublishWithRecordErrors || r.ErrorCount() == 0 {
		return true
	}
	// --force may publish despite skipped gaps, but still exits nonzero.
	res, ok := r.(*Result)
	return ok && res.ErrorCount() == res.gaps
}

func (o RunOptions) Run(ctx context.Context, paths []string, handle FileHandler) error {
	if o.Index != nil && (!o.Writer.OneToOneWriter || strings.Contains(o.Writer.SubDirPattern, "{")) {
		// Check before workers can create output and mask a missing prior run.
		o.outputErr = checkArchiveOutput(o.Writer.OutDir)
		if !o.Writer.OneToOneWriter && o.outputErr != nil {
			processed, err := o.Index.HasProcessedRecords()
			if err != nil {
				return err
			}
			if processed {
				return fmt.Errorf("cannot resume conversion: %w", o.outputErr)
			}
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	finishOutput, err := o.Writer.PrepareOutput(ctx, o.Walker)
	if err != nil {
		return err
	}
	pool := workerpool.New(ctx, o.Concurrency)
	o.Walker.WaitForReaders = pool.Wait
	pending := make(map[string]completedInput)
	var mu sync.Mutex
	var processingErr, walkErr error
	var dropped, salvaged, skippedBytes, failedFiles int64
	var publicationBlocked bool
	stats := stat.NewStats()
	walkErr = o.Walker.WalkInputs(ctx, paths, o.Continue, func(fs afero.Fs, path string) error {
		return pool.Submit(func() {
			completed, err := o.process(ctx, fs, path, handle)
			result := completed.result
			if errors.Is(err, filewalker.ErrSkipFile) && !diskspace.Exhausted(err) {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if result == nil {
					result = stat.NewResult(path)
				}
				result.AddError(err)
			}
			if err != nil || !o.publishable(result) {
				publicationBlocked = true
				failedFiles++
			} else if o.Publication == PublishWithRecordErrors && result.ErrorCount() > 0 {
				// A preserved record can be written despite a failed repair.
				failedFiles++
			}
			if res, ok := result.(*Result); ok {
				skippedBytes += res.skippedBytes
				switch res.Tail {
				case Drop:
					dropped++
				case Salvage:
					salvaged++
				}
			}
			for _, issue := range result.Errors() {
				if recordErr, ok := errors.AsType[warc.RecordError](issue); ok {
					slog.Error("Conversion error", "path", path, "error", issue, recordErr.DiagnosticAttrs(), recordErr.OffsetAttr())
				} else {
					slog.Error("Conversion error", "path", path, "error", issue)
				}
				if processingErr == nil || diskspace.Exhausted(issue) {
					processingErr = fmt.Errorf("%s: %w", path, issue)
				}
			}
			if err != nil && (!o.Continue || diskspace.Exhausted(err) || errors.Is(err, errDisk)) {
				cancel()
			}
			stats.Merge(result)
			message := "Converted file"
			if err != nil {
				message = "File conversion failed"
			} else if completed.cached {
				message = "Skipped already converted file"
			}
			slog.Info(message, "path", path, "records", result.Records(), "errors", result.ErrorCount(), result.WarningCounts().WarningAttrs(), "repaired", result.Repaired(), "legacyChunkedDigests", result.Legacy())
			if completed.key != "" {
				pending[completed.key] = completed
			}
		})
	})
	if diskspace.Exhausted(walkErr) {
		cancel()
	}
	pool.CloseWait()
	slog.Info("Total", "files", stats.Files, "records", stats.Records, "errors", stats.Errors,
		"dropped", dropped, "salvaged", salvaged, "skippedBytes", skippedBytes, "failedFiles", failedFiles,
		stats.WarningAttrs(),
		"repaired", stats.Repaired, "legacyChunkedDigests", stats.Legacy, "repairs", stats.Repairs,
		"dependentRepairs", stats.DependentRepairs, "unselected", stats.Unselected, "categories", stats.Categories)
	if stats.Errors > 0 && processingErr == nil {
		if stats.Errors == 1 {
			processingErr = errors.New("conversion completed with 1 error")
		} else {
			processingErr = fmt.Errorf("conversion completed with %d errors", stats.Errors)
		}
	}
	// Repair can publish corrected records while reporting input validation findings.
	// A failed input can leave partial records in any shared writer.
	canPublish := walkErr == nil && ctx.Err() == nil && !publicationBlocked &&
		!diskspace.Exhausted(processingErr)
	if err := errors.Join(walkErr, ctx.Err(), finishOutput(canPublish)); err != nil || !canPublish {
		return errors.Join(err, processingErr)
	}
	if dropped+salvaged+skippedBytes > 0 {
		return processingErr
	}
	for key, input := range pending {
		if err := o.Index.SaveVersionedFileStats(key, input.result, input.version); err != nil {
			return errors.Join(processingErr, err)
		}
	}
	if len(pending) > 0 {
		return errors.Join(processingErr, o.Index.Sync())
	}
	return processingErr
}

var errDisk = errors.New("output disk space check failed")

type checkpointVersion struct {
	ReadProfile string
	Source      []byte
	Output      string
	FirstDate   *time.Time
}

type completedInput struct {
	result  stat.Result
	key     string
	version []byte
	cached  bool
}

func checkArchiveOutput(dir string) error {
	found := false
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && (strings.HasSuffix(path, ".warc") || strings.HasSuffix(path, ".warc.gz")) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("output directory %q has no WARC files from the checkpointed run, use --new-index to start over", dir)
	}
	return nil
}

func (o RunOptions) reuseCheckpoint(path string, records int64, previous checkpointVersion, currentSource []byte) (bool, error) {
	if previous.ReadProfile != o.ReadProfile {
		return false, fmt.Errorf("conversion checkpoint has incompatible read settings for %s, use a fresh index and output directory", path)
	}
	output := o.Writer.OutDir
	if previous.Output != "" && previous.Output != output {
		return false, fmt.Errorf("conversion checkpoint belongs to output directory %q, use a fresh index for %q", previous.Output, output)
	}
	if o.Writer.OneToOneWriter && (previous.FirstDate != nil || !strings.Contains(o.Writer.SubDirPattern, "{")) && records > 0 {
		var date time.Time
		if previous.FirstDate != nil {
			date = *previous.FirstDate
		}
		output = o.Writer.OneToOneOutputPath(path, date)
		info, err := os.Lstat(output)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return false, fmt.Errorf("invalid checkpoint output %q", output)
		}
	} else if records > 0 && o.outputErr != nil {
		return false, fmt.Errorf("cannot resume conversion for %s: %w", path, o.outputErr)
	}
	if previous.Source != nil && !bytes.Equal(previous.Source, currentSource) {
		return false, fmt.Errorf("conversion input %q changed since its checkpoint, use a fresh index and output directory", path)
	}
	return true, nil
}

func (o RunOptions) process(ctx context.Context, fs afero.Fs, path string, handle FileHandler) (completedInput, error) {
	var key string
	var sourceVersion []byte
	if o.Index != nil {
		var err error
		key, err = filewalker.CheckpointKey(fs, path)
		if err != nil {
			return completedInput{}, err
		}
		sourceVersion = filewalker.SourceVersion(fs, path)
		cached, stored, err := o.Index.GetFileStatsWithVersion(key)
		if err != nil {
			return completedInput{}, err
		}
		if cached != nil {
			var previous checkpointVersion
			if stored != nil {
				if err := json.Unmarshal(stored, &previous); err != nil {
					return completedInput{}, fmt.Errorf("read conversion checkpoint: %w", err)
				}
			}
			reuse, err := o.reuseCheckpoint(path, cached.Records(), previous, sourceVersion)
			if err != nil {
				return completedInput{}, err
			}
			if reuse {
				return completedInput{result: cached, cached: true}, nil
			}
		}
	}
	if o.MinimumFree > 0 {
		free, err := diskspace.Free(o.Writer.OutDir)
		if err != nil {
			return completedInput{}, fmt.Errorf("%w at %s: %w", errDisk, o.Writer.OutDir, err)
		}
		if free < int64(o.MinimumFree) {
			return completedInput{}, fmt.Errorf("%w: %s has %d bytes free, requires %d", errDisk, o.Writer.OutDir, free, o.MinimumFree)
		}
	}
	result, date, err := o.convertFile(ctx, fs, path, handle, sourceVersion)
	completed := completedInput{result: result}
	if key == "" || err != nil || result == nil || !o.publishable(result) || hasRecovery(result) {
		return completed, err
	}
	version, err := json.Marshal(checkpointVersion{ReadProfile: o.ReadProfile, Source: sourceVersion, Output: o.Writer.OutDir, FirstDate: date})
	if err != nil {
		return completed, err
	}
	if o.Writer.OneToOneWriter {
		if err = o.Index.SaveVersionedFileStats(key, result, version); err == nil {
			err = o.Index.Sync()
		}
		return completed, err
	}
	completed.key, completed.version = key, version
	return completed, nil
}

// WriteRecord counts a converted record after the writer acknowledges it.
func WriteRecord(w warcwriterconfig.Writer, rec gowarc.WarcRecord, result stat.Result) error {
	if _, err := w.Write(rec); err != nil {
		return err
	}
	result.IncrRecords()
	return nil
}

type GetWriter func(string, time.Time) (warcwriterconfig.Writer, error)
type FileHandler func(context.Context, afero.Fs, string, GetWriter) (stat.Result, error)

// ConvertFile scopes publication to one input, including its input hooks.
func (o RunOptions) ConvertFile(ctx context.Context, fs afero.Fs, path string, handle FileHandler) (stat.Result, error) {
	result, _, err := o.convertFile(ctx, fs, path, handle, nil)
	return result, err
}

func (o RunOptions) convertFile(ctx context.Context, fs afero.Fs, path string, handle FileHandler, sourceVersion []byte) (stat.Result, *time.Time, error) {
	var finish func(bool) error
	var firstDate *time.Time
	get := func(name string, date time.Time) (warcwriterconfig.Writer, error) {
		writer, done, err := o.Writer.WriterForInput(ctx, name, date)
		finish = done
		if done != nil {
			firstDate = &date
		}
		return writer, err
	}
	result, err := filewalker.PrePostHookContext(ctx, fs, path, o.Open, o.Close, func(fs afero.Fs, path string) (stat.Result, error) {
		result, err := handle(ctx, fs, path, get)
		if err == nil && sourceVersion != nil && !bytes.Equal(sourceVersion, filewalker.SourceVersion(fs, path)) {
			return result, fmt.Errorf("conversion input %q changed during processing", path)
		}
		return result, err
	})
	if finish != nil {
		err = errors.Join(err, ctx.Err())
		err = errors.Join(err, finish(err == nil && result != nil && o.publishable(result)))
	}
	return result, firstDate, err
}
