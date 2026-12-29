// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warc"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcdigest"
)

const UnparsedHTTPHeaders = "unparseable embedded HTTP headers"

type Evidence struct {
	ResponseFramingError string            `json:"responseFramingError,omitempty"`
	ResponseEntityLength *int64            `json:"responseEntityLength,omitzero"`
	ResourceFramingError string            `json:"resourceFramingError,omitempty"`
	ResourceEntityLength *int64            `json:"resourceEntityLength,omitzero"`
	Stored               map[string]string `json:"storedBody,omitempty"`
	BlockVerified        bool              `json:"blockVerified,omitzero"`
	Header               string            `json:"header,omitempty"`
	Payload              map[string]string `json:"payload,omitempty"`
	Declared             string            `json:"declared,omitempty"`
	Issue                string            `json:"issue,omitempty"`
}

// ReadEvidence measures a specific occurrence selected by the header inventory.
func ReadEvidence(ctx context.Context, row *Entry, load loader.FileStorageLoader) (_ *Entry, err error) {
	c := row.Capture
	wr, err := load.RecordAtExtent(ctx, c.GetRef(), c.GetRle())
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, wr.Close()) }()
	if wr.RecordId() != c.GetRid() || wr.Type().String() != c.GetSrt() {
		return nil, errors.New("record changed since inventory")
	}
	unparsed := warc.UnparsedHTTP(wr)
	e, err := inventoryRecord(gowarc.Record{WarcRecord: wr, Position: gowarc.Position{Offset: c.GetOffset(), Size: c.GetRle(), Space: gowarc.Physical}}, c.GetSource(), c.GetFilename(), unparsed)
	if err != nil {
		return nil, err
	}
	if row.Issue != "" {
		e.Issue = row.Issue
	}
	if unparsed {
		e.Audit = &Evidence{Issue: UnparsedHTTPHeaders, Declared: c.GetDig()}
	} else {
		e.Audit, err = measureRecord(wr)
	}
	return e, err
}

func measureRecord(r gowarc.WarcRecord) (*Evidence, error) {
	ev := &Evidence{Declared: r.WarcHeader().Get(gowarc.WarcPayloadDigest)}
	if len(r.WarcHeader().GetAll(gowarc.WarcPayloadDigest)) > 1 {
		ev.Issue = "ambiguous payload digest"
		return ev, nil
	}
	if block, ok := r.Block().(gowarc.ProtocolHeaderBlock); ok && len(block.ProtocolHeaderBytes()) > 0 {
		ev.Header = HashString(string(block.ProtocolHeaderBytes()))
	}
	if d := r.WarcHeader().Get(gowarc.WarcBlockDigest); d != "" {
		ev.BlockVerified = warcdigest.Equal(d, r.Block().BlockDigest())
		if !ev.BlockVerified {
			ev.Issue = "block digest mismatch"
		}
	}
	if r.Type() == gowarc.Revisit {
		if n, err := loader.ResponseRevisitLength(r); err != nil {
			ev.ResponseFramingError = err.Error()
		} else if n >= 0 {
			ev.ResponseEntityLength = &n
		}
		framing, err := loader.ParseResourceRevisitFraming(r)
		if err != nil {
			ev.ResourceFramingError = err.Error()
		} else if framing.ContentLength >= 0 {
			ev.ResourceEntityLength = &framing.ContentLength
		}
	}
	if r.Type() != gowarc.Response && r.Type() != gowarc.Resource {
		return ev, nil
	}
	if r.Type() == gowarc.Response {
		if _, ok := r.Block().(gowarc.HttpResponseBlock); !ok {
			ev.Issue = "unsupported response payload boundary"
			return ev, nil
		}
	}
	raw, err := PayloadReader(r)
	if err != nil {
		return nil, err
	}
	ev.Payload, err = auditDigests(raw)
	if err != nil {
		return nil, err
	}
	if b, ok := r.Block().(gowarc.HttpBlock); ok && b.PayloadLength() >= 0 && b.PayloadLength() < b.Size()-int64(len(b.ProtocolHeaderBytes())) {
		stored, err := b.RawBytes()
		if err != nil {
			return nil, err
		}
		if _, err = io.CopyN(io.Discard, stored, int64(len(b.ProtocolHeaderBytes()))); err != nil {
			return nil, err
		}
		ev.Stored, err = auditDigests(stored)
		if err != nil {
			return nil, err
		}
	}
	if ev.Issue == "" && ev.Declared != "" && !ev.Matches(ev.Declared) {
		ev.Issue = "donor payload digest mismatch"
	}
	return ev, nil
}

func auditDigests(raw io.Reader) (map[string]string, error) {
	m, a, b, c := md5.New(), sha1.New(), sha256.New(), sha512.New()
	if _, err := io.Copy(io.MultiWriter(m, a, b, c), raw); err != nil {
		return nil, err
	}
	return map[string]string{"md5": hex.EncodeToString(m.Sum(nil)), "sha1": hex.EncodeToString(a.Sum(nil)), "sha256": hex.EncodeToString(b.Sum(nil)), "sha512": hex.EncodeToString(c.Sum(nil))}, nil
}

func (e *Evidence) Matches(label string) bool {
	return MatchesDigest(e.Payload, label)
}

func MatchesDigest(values map[string]string, label string) bool {
	alg, b, err := warcdigest.Parse(label)
	return err == nil && values[alg] == hex.EncodeToString(b)
}
