// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcwriterconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/hooks"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/publication"
)

const DefaultDateFormat = "2006-1-2"

// Writer is the common output API for a file writer and a writer pool.
type Writer interface {
	Write(gowarc.WarcRecord) (gowarc.WriteResult, error)
	Close() error
}

type WarcWriterConfig struct {
	options               WarcWriterOptions
	reservations          sync.Map
	compressed            bool
	FilePrefix            string
	DefaultTime           time.Time
	OutDir                string
	TmpDir                string
	Flush                 bool
	WarcVersion           *gowarc.WarcVersion
	WarcFileNameGenerator string
	SubDirPattern         string
	writers               map[string]Writer
	sharedStage           *sharedOutputStage
	WarcInfoFunc          func(recordBuilder gowarc.WarcRecordBuilder) error
	writersGuard          sync.Mutex
	OneToOneWriter        bool
	openOutputFileHook    hooks.OpenOutputFileHook
	closeOutputFileHook   hooks.CloseOutputFileHook
	FileWriterOptions     []gowarc.FileWriterOption
}

type WarcWriterOptions struct {
	WarcVersion           string
	OutDir                string
	DefaultTime           string
	OpenOutputFileHook    string
	CloseOutputFileHook   string
	Compress              bool
	CompressionLevel      int
	ConcurrentWriters     int
	MaxFileSize           bytesize.Size
	FilePrefix            string
	SubDirPattern         string
	WarcFileNameGenerator string
	Flush                 bool
	OneToOneWriter        bool
	WarcInfoFunc          func(recordBuilder gowarc.WarcRecordBuilder) error
	TmpDir                string
}

func DefaultWarcWriterOptions() *WarcWriterOptions {
	return &WarcWriterOptions{
		WarcVersion:       "1.1",
		DefaultTime:       time.Now().Format(DefaultDateFormat),
		Compress:          true,
		CompressionLevel:  1,
		ConcurrentWriters: 1,
	}
}

func WithDefaultTime(time string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.DefaultTime = time
	}
}

func WithWarcVersion(version string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.WarcVersion = version
	}
}

func WithOutDir(outDir string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.OutDir = outDir
	}
}

func WithOpenOutputFileHook(hook string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.OpenOutputFileHook = hook
	}
}

func WithCloseOutputFileHook(hook string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.CloseOutputFileHook = hook
	}
}

func WithCompress(compress bool) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.Compress = compress
	}
}

func WithCompressionLevel(level int) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.CompressionLevel = level
	}
}

func WithConcurrentWriters(writers int) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.ConcurrentWriters = writers
	}
}

func WithMaxFileSize(size bytesize.Size) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.MaxFileSize = size
	}
}

func WithFilePrefix(prefix string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.FilePrefix = prefix
	}
}

func WithSubDirPattern(pattern string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.SubDirPattern = pattern
	}
}

func WithWarcFileNameGenerator(generator string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.WarcFileNameGenerator = generator
	}
}

func WithFlush(flush bool) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.Flush = flush
	}
}

func WithOneToOneWriter(oneToOne bool) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.OneToOneWriter = oneToOne
	}
}

func WithWarcInfoFunc(f func(recordBuilder gowarc.WarcRecordBuilder) error) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.WarcInfoFunc = f
	}
}

func WithBufferTmpDir(tmpDir string) func(*WarcWriterOptions) {
	return func(w *WarcWriterOptions) {
		w.TmpDir = tmpDir
	}
}

func New(cmd string, options ...func(*WarcWriterOptions)) (*WarcWriterConfig, error) {
	o := DefaultWarcWriterOptions()
	for _, option := range options {
		option(o)
	}

	return o.Build(cmd)
}

func (o WarcWriterOptions) Build(cmd string) (*WarcWriterConfig, error) {
	if o.MaxFileSize < 0 {
		return nil, errors.New("negative maximum file size")
	}
	var err error
	var outDir string
	if outDir, err = filepath.Abs(o.OutDir); err != nil {
		return nil, err
	}
	if outDir, err = filepath.EvalSymlinks(outDir); err != nil {
		return nil, err
	}
	if f, err := os.Lstat(outDir); err != nil {
		return nil, fmt.Errorf("failed to stat output directory '%s': %w", outDir, err.(*os.PathError).Err)
	} else if !f.IsDir() {
		return nil, fmt.Errorf("specified output directory is not a directory: %s", outDir)
	}

	var defaultTime time.Time
	if t, err := time.Parse(DefaultDateFormat, o.DefaultTime); err != nil {
		return nil, err
	} else {
		defaultTime = t.Add(12 * time.Hour)
	}

	var version *gowarc.WarcVersion
	switch o.WarcVersion {
	case "1.0":
		version = gowarc.V1_0
	case "1.1":
		version = gowarc.V1_1
	default:
		return nil, fmt.Errorf("unknown WARC version: %s", o.WarcVersion)
	}

	openOutputFileHook, err := hooks.NewOpenOutputFileHook(cmd, o.OpenOutputFileHook)
	if err != nil {
		return nil, err
	}

	closeOutputFileHook, err := hooks.NewCloseOutputFileHook(cmd, o.CloseOutputFileHook)
	if err != nil {
		return nil, err
	}

	if o.OneToOneWriter || o.WarcFileNameGenerator == "identity" {
		o.OneToOneWriter = true
		// Only one writer with unrestricted size to allow for one to one mapping
		o.ConcurrentWriters = 1
		o.MaxFileSize = 0
		o.WarcFileNameGenerator = "identity"
	}

	fileWriterOptions := []gowarc.FileWriterOption{
		gowarc.WithCompression(o.Compress),
		gowarc.WithCompressionLevel(o.CompressionLevel),
		gowarc.WithMaxFileSize(int64(o.MaxFileSize)),
		gowarc.WithFlush(o.Flush),
		gowarc.WithWarcInfoFunc(o.WarcInfoFunc),
		gowarc.WithRecordOptions(gowarc.WithVersion(version), gowarc.WithBufferTmpDir(o.TmpDir)),
	}

	return &WarcWriterConfig{
		options:               o,
		Flush:                 o.Flush,
		compressed:            o.Compress,
		DefaultTime:           defaultTime,
		OutDir:                outDir,
		FilePrefix:            o.FilePrefix,
		SubDirPattern:         o.SubDirPattern,
		WarcFileNameGenerator: o.WarcFileNameGenerator,
		openOutputFileHook:    openOutputFileHook,
		closeOutputFileHook:   closeOutputFileHook,
		writers:               make(map[string]Writer),
		FileWriterOptions:     fileWriterOptions,
		WarcVersion:           version,
		OneToOneWriter:        o.OneToOneWriter,
	}, nil
}

// Options returns the settings used to construct this writer.
func (w *WarcWriterConfig) Options() WarcWriterOptions {
	o := w.options
	o.FilePrefix = w.FilePrefix
	o.OutDir = w.OutDir
	return o
}

// OneToOneOutputPath returns the final filename for an input and its first record date.
func (w *WarcWriterConfig) OneToOneOutputPath(path string, date time.Time) string {
	dir := filepath.Join(w.OutDir, parseSubdirPattern(w.SubDirPattern, date))
	_, name := NewIdentityNamer(path, w.FilePrefix, dir).NewWarcfileName()
	if w.compressed {
		name += ".gz"
	}
	return filepath.Join(dir, name)
}

// ReserveOutput claims the final one-to-one filename across concurrent writers.
func (w *WarcWriterConfig) ReserveOutput(path string, date time.Time) (func() error, error) {
	dest := w.OneToOneOutputPath(path, date)
	if err := os.MkdirAll(filepath.Dir(dest), 0777); err != nil {
		return nil, err
	}
	lock := dest + ".reserve"
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("reserve %s for %s: %w", dest, path, err)
	}
	release := func() error { return os.Remove(lock) }
	if err = f.Close(); err != nil {
		return nil, errors.Join(err, release())
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return nil, errors.Join(fmt.Errorf("reserve %s for %s: %w", dest, path, err), release())
	}
	return release, nil
}

func (w *WarcWriterConfig) GetWarcWriter(path string, warcDate time.Time) (Writer, error) {
	return w.GetWarcWriterContext(context.Background(), path, warcDate)
}

func (w *WarcWriterConfig) GetWarcWriterContext(ctx context.Context, path string, warcDate time.Time) (Writer, error) {
	var namer gowarc.WarcFileNameGenerator
	var dir string

	subDir := parseSubdirPattern(w.SubDirPattern, warcDate)

	if subDir != "" {
		dir = filepath.Join(w.OutDir, subDir)
	} else {
		dir = w.OutDir
	}
	if w.sharedStage != nil {
		rel, err := filepath.Rel(w.OutDir, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("invalid output subdirectory %q", subDir)
		}
		dir = filepath.Join(w.sharedStage.dir, rel)
	}
	// create output directory if it does not exist
	if err := os.MkdirAll(dir, 0777); err != nil {
		return nil, err
	}

	switch w.WarcFileNameGenerator {
	case "identity":
		namer = NewIdentityNamer(path, w.FilePrefix, dir)
	case "nedlib":
		namer = NewNedlibNamer(path, w.FilePrefix, dir)
	default:
		namer = NewDefaultNamer(w.FilePrefix, dir)
	}

	if w.OneToOneWriter {
		release, err := w.ReserveOutput(path, warcDate)
		if err != nil {
			return nil, err
		}
		openHook := w.openOutputFileHook.WithSrcFileName(path)
		closeHook := w.closeOutputFileHook.WithSrcFileName(path)
		opts := make([]gowarc.FileWriterOption, 0, len(w.FileWriterOptions)+3)
		opts = append(opts, w.FileWriterOptions...)
		opts = append(opts,
			gowarc.WithFileNameGenerator(namer),
			gowarc.WithBeforeFileCreationHook(func(name string) error { return openHook.RunContext(ctx, name) }),
			gowarc.WithAfterFileCreationHook(func(name string, size int64, id string) error {
				return closeHook.RunContext(ctx, name, size, id)
			}),
		)
		ww, err := gowarc.NewFileWriter(opts...)
		if err != nil {
			return nil, errors.Join(err, release())
		}
		w.reservations.Store(ww, release)
		return ww, nil
	}

	w.writersGuard.Lock()
	defer w.writersGuard.Unlock()

	ww, ok := w.writers[subDir]
	if ok {
		return ww, nil
	}

	opts := make([]gowarc.FileWriterOption, 0, len(w.FileWriterOptions)+1)
	opts = append(opts, w.FileWriterOptions...)
	opts = append(opts, gowarc.WithFileNameGenerator(namer))
	if stage := w.sharedStage; stage != nil {
		opts = append(opts,
			gowarc.WithBeforeFileCreationHook(func(name string) error {
				return w.openStagedOutput(ctx, stage, name)
			}),
			gowarc.WithAfterFileCreationHook(func(name string, size int64, id string) error {
				stage.mu.Lock()
				defer stage.mu.Unlock()
				stage.files = append(stage.files, stagedWARC{name: name, size: size, infoID: id})
				return nil
			}))
	} else {
		opts = append(opts,
			gowarc.WithBeforeFileCreationHook(func(name string) error { return w.openOutputFileHook.RunContext(ctx, name) }),
			gowarc.WithAfterFileCreationHook(func(name string, size int64, id string) error {
				return w.closeOutputFileHook.RunContext(ctx, name, size, id)
			}))
	}
	var err error
	if w.options.ConcurrentWriters == 1 {
		ww, err = gowarc.NewFileWriter(opts...)
	} else {
		ww, err = gowarc.NewWriterPool(w.options.ConcurrentWriters, opts...)
	}
	if err != nil {
		return nil, err
	}
	w.writers[subDir] = ww

	return ww, nil
}

func (w *WarcWriterConfig) Close() error {
	var closeErr error
	for _, writer := range w.writers {
		err := writer.Close()
		if err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("error closing WARC writer: %w", err))
		}
	}
	clear(w.writers)
	return closeErr
}

// ForDirectory creates an independent writer scope with the same output policy.
// No writer or mutex is shared with the template.
func (w *WarcWriterConfig) ForDirectory(dir string) *WarcWriterConfig {
	return &WarcWriterConfig{
		options:               w.options,
		OneToOneWriter:        w.OneToOneWriter,
		Flush:                 w.Flush,
		compressed:            w.compressed,
		FilePrefix:            w.FilePrefix,
		DefaultTime:           w.DefaultTime,
		OutDir:                dir,
		TmpDir:                w.TmpDir,
		WarcVersion:           w.WarcVersion,
		WarcFileNameGenerator: w.WarcFileNameGenerator,
		SubDirPattern:         w.SubDirPattern,
		writers:               make(map[string]Writer),
		openOutputFileHook:    w.openOutputFileHook,
		closeOutputFileHook:   w.closeOutputFileHook,
		FileWriterOptions:     append([]gowarc.FileWriterOption(nil), w.FileWriterOptions...),
	}
}

func (w *WarcWriterConfig) FinishIdentity(writer Writer) error {
	err := writer.Close()
	if release, ok := w.reservations.LoadAndDelete(writer); ok {
		err = errors.Join(err, release.(func() error)())
	}
	return err
}

// WriterForInput stages one-to-one output until its input has been processed.
// For a shared writer the run owns publication and finish is nil.
func (w *WarcWriterConfig) WriterForInput(ctx context.Context, path string, date time.Time) (Writer, func(bool) error, error) {
	if !w.OneToOneWriter {
		writer, err := w.GetWarcWriterContext(ctx, path, date)
		return writer, nil, err
	}
	release, err := w.ReserveOutput(path, date)
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(w.OutDir, parseSubdirPattern(w.SubDirPattern, date))
	stage, err := os.MkdirTemp(dir, ".conversion-")
	if err != nil {
		return nil, nil, errors.Join(err, release())
	}
	openHook := w.openOutputFileHook.WithSrcFileName(path)
	closeHook := w.closeOutputFileHook.WithSrcFileName(path)
	var staged, infoID string
	var size int64
	opts := append([]gowarc.FileWriterOption(nil), w.FileWriterOptions...)
	opts = append(opts, gowarc.WithFileNameGenerator(NewIdentityNamer(path, w.FilePrefix, stage)),
		gowarc.WithBeforeFileCreationHook(func(name string) error {
			return openHook.RunContext(ctx, filepath.Join(dir, filepath.Base(name)))
		}), gowarc.WithAfterFileCreationHook(func(name string, n int64, id string) error {
			staged, size, infoID = name, n, id
			return nil
		}))
	writer, err := gowarc.NewFileWriter(opts...)
	if err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(stage), release())
	}
	finish := func(success bool) (err error) {
		defer func() { err = errors.Join(err, os.RemoveAll(stage), release()) }()
		err = writer.Close()
		if err != nil || !success {
			return err
		}
		if staged == "" {
			return errors.New("conversion writer closed without an output file")
		}
		dest := filepath.Join(dir, filepath.Base(staged))
		return publishStaged(staged, dest, w.OutDir, publication.SyncDir, func() error { return closeHook.RunContext(ctx, dest, size, infoID) })
	}
	return writer, finish, nil
}

// publishStaged makes a completed file durable before reporting its final name to the hook.
func publishStaged(staged, dest, root string, syncDir func(string) error, afterPublish func() error) (err error) {
	dir := filepath.Dir(dest)
	file, e := os.OpenFile(staged, os.O_RDWR, 0)
	if e != nil {
		return e
	}
	original, e := file.Stat()
	err = errors.Join(e, file.Sync(), file.Close())
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		err = publication.Rename(staged, dest, false)
	} else {
		err = os.Link(staged, dest)
	}
	if err != nil {
		return err
	}
	for parent := dir; ; parent = filepath.Dir(parent) {
		err = syncDir(parent)
		if err != nil || filepath.Clean(parent) == filepath.Clean(root) || filepath.Dir(parent) == parent {
			break
		}
	}
	if err == nil {
		err = afterPublish()
	}
	if err != nil {
		err = errors.Join(err, removePublished(dest, original, syncDir))
	}
	return err
}

func removePublished(dest string, original os.FileInfo, syncDir func(string) error) error {
	published, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && os.SameFile(original, published) {
		return errors.Join(os.Remove(dest), syncDir(filepath.Dir(dest)))
	}
	return err
}
