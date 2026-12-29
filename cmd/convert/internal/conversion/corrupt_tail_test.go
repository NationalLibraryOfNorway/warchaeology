// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
)

func TestScanCorruptTail(t *testing.T) {
	var member bytes.Buffer
	w := gzip.NewWriter(&member)
	if _, err := w.Write([]byte("WARC/1.1\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []string{warcSignature, member.String()} {
		data := gzipSignature + strings.Repeat("x", tailScanSize-1-len(gzipSignature)) + sig
		if _, err := scanCorruptTail(t.Context(), strings.NewReader(data), 0); err == nil {
			t.Fatal("missed signature across buffer boundary")
		}
	}
	data := "x" + gzipSignature + strings.Repeat("x", 2*tailScanSize) + gzipSignature
	end, err := scanCorruptTail(t.Context(), strings.NewReader(data), 1)
	if err != nil || end != int64(len(data)) {
		t.Fatalf("end=%d err=%v", end, err)
	}
}

func TestScanCorruptTailProbeCloseError(t *testing.T) {
	// A non-final stored block yields five bytes before the invalid block
	// type. ReadFull succeeds, leaving Close to report the corruption.
	const header = gzipSignature + "\x00\x00\x00\x00\x00\x00\xff"
	const block = "\x00\x05\x00\xfa\xff"
	data := gzipSignature + header + block + "other" + "\x07"
	end, err := scanCorruptTail(t.Context(), strings.NewReader(data), 0)
	if err != nil || end != int64(len(data)) {
		t.Fatalf("false gzip signature: end=%d err=%v", end, err)
	}

	damaged := header + block + warcSignature + "\x07"
	if found, err := gzipWARCAt(strings.NewReader(damaged), 0); !found && err == nil {
		t.Fatal("ignored a later damaged WARC member")
	}
}

func TestVerifyIncompleteTail(t *testing.T) {
	rec := gowarc.Record{Position: gowarc.Position{Space: gowarc.Physical, Size: 20}}
	src := failedTailRead{io.ErrClosedPipe}
	if err := verifyIncompleteTail(t.Context(), src, rec); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("lost storage error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifyIncompleteTail(ctx, src, rec); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

type failedTailRead struct{ err error }

func (f failedTailRead) ReadAt(p []byte, off int64) (int, error) {
	if off == 0 {
		return copy(p, gzipSignature), nil
	}
	return 0, f.err
}

func TestCorruptTailPreservesErrors(t *testing.T) {
	rec := gowarc.Record{Position: gowarc.Position{Size: 20}}
	for _, fault := range []error{flate.CorruptInputError(10), gzip.ErrChecksum} {
		cause := &gowarc.RecordFramingError{Stage: gowarc.RecordBlock, Err: fault}
		_, err := corruptTailSize(t.Context(), failedTailRead{io.ErrClosedPipe}, rec, cause)
		if !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, cause) {
			t.Fatalf("lost read failure or original cause: %v", err)
		}
		joined := errors.Join(cause, io.ErrClosedPipe)
		if _, err := corruptTailSize(t.Context(), nil, rec, joined); err != joined {
			t.Fatalf("lost joined error: %v", err)
		}
	}
}
