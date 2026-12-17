// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func hasGzipSuffix(name string) bool { return strings.EqualFold(filepath.Ext(name), ".gz") }

// ReadIndex decompresses concatenated gzip members when the input has a .gz suffix.
func ReadIndex(name string, r io.Reader, consume func(io.Reader) error) error {
	if hasGzipSuffix(name) {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		return errors.Join(consume(gz), gz.Close())
	}
	return consume(r)
}

// WalkIndex reads an uncompressed stream and annotates row errors with their line number.
func WalkIndex(ctx context.Context, r io.Reader, emit func(*Capture) error) error {
	d := RowDecoder{recoverRequest: true}
	reader := bufio.NewReader(r)
	for line := 1; ; line++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := readIndexLine(reader)
		if err == io.EOF {
			return nil
		}
		if err == nil {
			var c *Capture
			c, err = d.Decode(bytes.TrimRight(row, "\r\n"), false)
			if err == nil && c != nil {
				err = emit(c)
			}
		}
		if err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
	}
}

// FlatIndex serves concurrent range queries against a sorted, immutable local file.
type FlatIndex struct {
	path    string
	file    *os.File
	info    os.FileInfo
	decoder RowDecoder
	start   int64
	gzip    bool
}

func OpenFlat(path string) (*FlatIndex, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("expected regular index file"), f.Close())
	}
	idx := &FlatIndex{decoder: RowDecoder{recoverRequest: true}, file: f, path: path, info: info, gzip: hasGzipSuffix(path)}
	// Only inspect the first row at startup, including for ordinary gzip.
	err = ReadIndex(path, io.NewSectionReader(f, 0, info.Size()), func(r io.Reader) error {
		line, err := readIndexLine(bufio.NewReader(r))
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		c, err := idx.decoder.Decode(bytes.TrimRight(line, "\r\n"), false)
		if err == nil && c == nil {
			idx.start = int64(len(line))
		}
		return err
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", path, err), f.Close())
	}
	return idx, nil
}

func (f *FlatIndex) Close() error { return f.file.Close() }

func readIndexLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		// Copy before the next read reuses the buffer. Exports may contain URLs
		// larger than the reader buffer or the HTTP upload limit.
		prefix := bytes.Clone(line)
		var tail []byte
		tail, err = r.ReadBytes('\n')
		line = append(prefix, tail...)
	}
	if err == io.EOF && len(line) > 0 {
		err = nil
	}
	return line, err
}

// lowerBound seeks to the first matching row, including duplicates. lo always
// starts a row. hi may be inside a row to guarantee progress on wide records.
func lowerBound(ctx context.Context, f io.ReaderAt, start, end int64, d RowDecoder, key string) (int64, error) {
	lo, hi := start, end
	r := bufio.NewReader(nil)
	for lo < hi {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		mid := lo + (hi-lo)/2
		pos := mid
		if mid > lo {
			// Include the previous byte so a probe exactly at a row start stays there.
			r.Reset(io.NewSectionReader(f, mid-1, end-mid+1))
			fragment, err := readIndexLine(r)
			if err != nil {
				return 0, err
			}
			pos = mid - 1 + int64(len(fragment))
		} else {
			r.Reset(io.NewSectionReader(f, mid, end-mid))
		}
		if pos >= hi {
			hi = mid
			continue
		}
		row, err := readIndexLine(r)
		if err != nil {
			return 0, err
		}
		if rowKey(row, d) < key {
			lo = pos + int64(len(row))
		} else {
			hi = mid
		}
	}
	return lo, nil
}

func rowKey(line []byte, d RowDecoder) string {
	key, _, _ := bytes.Cut(line, []byte{d.Delimiter()})
	return string(key) + " "
}

// Check verifies that the path still identifies the index opened at startup.
func (f *FlatIndex) Check() error {
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, f.info) || info.Size() != f.info.Size() || !info.ModTime().Equal(f.info.ModTime()) {
		return fmt.Errorf("index changed; restart the server")
	}
	return nil
}

func (f *FlatIndex) Scan(ctx context.Context, lo, hi string, emit func(*Capture) error) error {
	if err := f.Check(); err != nil {
		return err
	}
	size := f.info.Size()
	pos := f.start
	if f.gzip {
		pos = 0
	} else if lo != "" {
		var err error
		pos, err = lowerBound(ctx, f.file, f.start, size, f.decoder, lo)
		if err != nil {
			return err
		}
	}
	return ReadIndex(f.path, io.NewSectionReader(f.file, pos, size-pos), func(input io.Reader) error {
		r := bufio.NewReader(input)
		if f.gzip && f.start > 0 {
			if _, err := readIndexLine(r); err != nil {
				return err
			}
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, err := readIndexLine(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			key := rowKey(line, f.decoder)
			if hi != "" && key >= hi {
				return nil
			}
			if key < lo {
				continue
			}
			d := f.decoder
			c, err := d.Decode(bytes.TrimRight(line, "\r\n"), false)
			if err != nil {
				return err
			}
			if c == nil {
				return fmt.Errorf("unexpected legend within index")
			}
			if err := emit(c); err != nil {
				return err
			}
		}
	})
}
