// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package repair

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
)

type blockFingerprint struct {
	size   int64
	sha256 string
}

// Measure the content block independently of digest labels, WARC headers,
// record separators and gzip framing.
func fingerprint(r gowarc.WarcRecord) (blockFingerprint, error) {
	raw, err := r.Block().RawBytes()
	if err != nil {
		return blockFingerprint{}, err
	}
	h := sha256.New()
	n, err := io.Copy(h, raw)
	if err != nil {
		return blockFingerprint{}, err
	}
	if n != r.Block().Size() {
		return blockFingerprint{}, fmt.Errorf("read %d of %d block bytes", n, r.Block().Size())
	}
	return blockFingerprint{n, fmt.Sprintf("%x", h.Sum(nil))}, nil
}

// Field reserialization can normalize whitespace or re-encode values.
// Only allow inserting CR before a bare LF in fields, or appending the
// missing CRLF to an HTTP header. Compare streams without buffering a block.
func verifyLineEdit(source, edited gowarc.WarcRecord, fields bool) error {
	a, err := source.Block().RawBytes()
	if err != nil {
		return errors.Join(errBlockCopy, err)
	}
	b, err := edited.Block().RawBytes()
	if err != nil {
		return errors.Join(errBlockCopy, err)
	}
	input, output := bufio.NewReader(a), bufio.NewReader(b)
	match := func(want byte) error {
		got, err := output.ReadByte()
		if err != nil && err != io.EOF {
			return errors.Join(errBlockCopy, err)
		}
		if err == io.EOF || got != want {
			return errUnexpectedEdit
		}
		return nil
	}
	var prev byte
	for {
		c, err := input.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.Join(errBlockCopy, err)
		}
		if fields && c == '\n' && prev != '\r' {
			if err := match('\r'); err != nil {
				return err
			}
		}
		if err := match(c); err != nil {
			return err
		}
		prev = c
	}
	if !fields {
		for _, c := range []byte("\r\n") {
			if err := match(c); err != nil {
				return err
			}
		}
	}
	if _, err := output.ReadByte(); err == nil {
		return errUnexpectedEdit
	} else if err != io.EOF {
		return errors.Join(errBlockCopy, err)
	}
	return nil
}

var errUnexpectedEdit = errors.New("refused changes beyond the requested embedded line endings")

func logBlock(rec gowarc.Record, path string, before, after blockFingerprint) {
	slog.Info("Repair block comparison", "path", path, warc.OffsetAttr(rec), "blockChanged", before != after,
		"originalBytes", before.size, "outputBytes", after.size, "originalSHA256", before.sha256, "outputSHA256", after.sha256)
}
