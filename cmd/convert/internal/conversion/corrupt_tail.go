// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/nationallibraryofnorway/gowarc/v7"
)

// Only accept direct decoder failures. In particular, a joined close or
// storage error must never be turned into a successful drop.
func corruptTailSize(ctx context.Context, src io.ReaderAt, rec gowarc.Record, cause error) (int64, error) {
	frame, ok := cause.(*gowarc.RecordFramingError)
	if !ok || frame.Stage == gowarc.GzipHeader {
		return 0, cause
	}
	_, deflate := frame.Err.(flate.CorruptInputError)
	if !deflate && frame.Err != gzip.ErrChecksum {
		return 0, cause
	}
	compressed, err := gzipAt(src, rec.Offset)
	if err != nil || !compressed {
		return 0, errors.Join(cause, err)
	}

	if frame.Err == gzip.ErrChecksum {
		// A checksum mismatch consumes the trailer. Any following bytes
		// disqualify this member, even if they aren't a recognizable record.
		var next [1]byte
		n, err := src.ReadAt(next[:], rec.Offset+rec.Size)
		if n != 0 || err != io.EOF {
			return 0, errors.Join(cause, err)
		}
		return rec.Size, nil
	}

	end, err := scanCorruptTail(ctx, src, rec.Offset)
	if err != nil || end-rec.Offset < rec.Size {
		return 0, errors.Join(cause, err)
	}
	return end - rec.Offset, nil
}

func gzipAt(src io.ReaderAt, off int64) (bool, error) {
	var magic [len(gzipSignature)]byte
	_, err := src.ReadAt(magic[:], off)
	return string(magic[:]) == gzipSignature, err
}

// Physical EOF alone cannot rule out a truncated DEFLATE block swallowing
// the next member. Check the original bytes before accepting either policy.
func verifyIncompleteTail(ctx context.Context, src io.ReaderAt, rec gowarc.Record) error {
	if src == nil || rec.Space != gowarc.Physical || rec.Size < int64(len(gzipSignature)) {
		return nil
	}
	compressed, err := gzipAt(src, rec.Offset)
	if err != nil || !compressed {
		return err
	}
	end, err := scanCorruptTail(ctx, src, rec.Offset)
	if err == nil && end != rec.Offset+rec.Size {
		return fmt.Errorf("incomplete gzip member ends at %d, input ends at %d", rec.Offset+rec.Size, end)
	}
	return err
}

const (
	warcSignature = "WARC/"
	gzipSignature = "\x1f\x8b\x08"
	tailScanSize  = 128 * 1024
)

// Start at the damaged member, since the decoder may have read past it.
func scanCorruptTail(ctx context.Context, src io.ReaderAt, member int64) (int64, error) {
	const overlap = len(warcSignature) - 1
	buf := make([]byte, tailScanSize)
	off := member
	// Both callers have already read and verified the gzip signature.
	keep := copy(buf, gzipSignature)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := src.ReadAt(buf[keep:], off+int64(keep))
		n += keep
		if err != nil && err != io.EOF {
			return 0, err
		}
		start := 0
		if off == member {
			start = len(gzipSignature)
		}
		// Check gzip first so a stored block reports its member offset,
		// rather than the offset of the literal WARC header inside it.
		for pos := start; pos < n; {
			i := bytes.Index(buf[pos:n], []byte(gzipSignature))
			if i < 0 {
				break
			}
			pos += i
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			found, probeErr := gzipWARCAt(src, off+int64(pos))
			if probeErr != nil {
				return 0, probeErr
			}
			if found {
				return 0, fmt.Errorf("possible later gzip WARC record at offset %d", off+int64(pos))
			}
			pos++
		}
		if off == member {
			if i := bytes.Index(buf[:n], []byte(warcSignature)); i >= 0 && ownWARCSignature(buf[:i+len(warcSignature)]) {
				start = i + len(warcSignature)
			}
		}
		if i := bytes.Index(buf[start:n], []byte(warcSignature)); i >= 0 {
			return 0, fmt.Errorf("possible later WARC record at offset %d", off+int64(start+i))
		}
		if err == io.EOF {
			return off + int64(n), ctx.Err()
		}
		if n != len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		// Retain enough overlap to recognize signatures split across reads.
		keep = copy(buf, buf[n-overlap:])
		off += int64(n - keep)
	}
}

// A stored DEFLATE block can expose the member's own WARC/ as literal
// bytes. Stop just before the slash. Only the member's own signature
// should yield exactly "WARC" and then run out of compressed input.
func ownWARCSignature(prefix []byte) bool {
	z, err := gzip.NewReader(bytes.NewReader(prefix[:len(prefix)-1]))
	if err != nil {
		return false
	}
	z.Multistream(false)
	var sig [len(warcSignature)]byte
	n, err := io.ReadFull(z, sig[:])
	_ = z.Close() // The probe deliberately ends inside the member.
	return err == io.ErrUnexpectedEOF && string(sig[:n]) == "WARC"
}

// Random compressed bytes can contain gzip magic. Only inflate enough to
// identify a WARC signature, even if the later record is itself damaged.
func gzipWARCAt(src io.ReaderAt, pos int64) (bool, error) {
	z, err := gzip.NewReader(io.NewSectionReader(src, pos, math.MaxInt64-pos))
	if err == nil {
		z.Multistream(false)
		var sig [len(warcSignature)]byte
		_, err = io.ReadFull(z, sig[:])
		closeErr := z.Close()
		if err == nil {
			if string(sig[:]) == warcSignature {
				return true, closeErr
			}
			// ReadFull can mask a decoder error returned with the last
			// byte. Classify it like any other failed signature probe.
			err = closeErr
		}
	}
	if _, invalid := err.(flate.CorruptInputError); invalid || err == gzip.ErrHeader || err == gzip.ErrChecksum || err == io.EOF || err == io.ErrUnexpectedEOF {
		return false, nil
	}
	return false, err
}
