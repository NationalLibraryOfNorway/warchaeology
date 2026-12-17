// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package arcreader

import (
	"bufio"
	"errors"
	"io"
	"iter"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/spf13/afero"
)

type ArcFileReader struct {
	file           afero.File
	initialOffset  int64
	warcReader     *unmarshaler
	countingReader *CountingReader
	bufferedReader *bufio.Reader
}

func NewArcFileReader(fs afero.Fs, filename string, offset int64, opts ...gowarc.WarcRecordOption) (*ArcFileReader, error) {
	file, err := fs.Open(filename)
	if err != nil {
		return nil, err
	}

	wf := &ArcFileReader{
		file:       file,
		warcReader: &unmarshaler{opts: opts},
	}
	_, err = file.Seek(offset, 0)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}

	wf.countingReader = NewCountingReader(file)
	wf.initialOffset = offset
	wf.bufferedReader = bufio.NewReaderSize(wf.countingReader, 4*1024)
	return wf, nil
}

// RetainPartialRecords transfers ownership of a final incomplete block to the caller.
func (wf *ArcFileReader) RetainPartialRecords() { wf.warcReader.retain = true }

func (wf *ArcFileReader) Next() (gowarc.Record, error) {
	positionBefore := wf.initialOffset + wf.countingReader.N() - int64(wf.bufferedReader.Buffered())

	record, recordOffset, validation, err := wf.warcReader.Unmarshal(wf.bufferedReader)

	positionAfter := wf.initialOffset + wf.countingReader.N() - int64(wf.bufferedReader.Buffered())
	offset := positionBefore + recordOffset
	size := positionAfter - offset

	return gowarc.Record{
		WarcRecord: record,
		Position:   gowarc.Position{Offset: offset, Size: size, Space: gowarc.Physical},
		Validation: validation,
	}, err
}

func (wf *ArcFileReader) Records() iter.Seq2[gowarc.Record, error] {
	return func(yield func(gowarc.Record, error) bool) {
		for {
			rec, err := wf.Next()
			if err == io.EOF {
				return
			}
			if !yield(rec, err) {
				return
			}
			if err != nil {
				return
			}
		}
	}
}

func (wf *ArcFileReader) Close() error {
	return wf.file.Close()
}
