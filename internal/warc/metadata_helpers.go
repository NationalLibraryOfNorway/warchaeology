// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"strings"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/nationallibraryofnorway/whatwg-url/url"
)

type Metadata struct {
	Url        string `json:"url,omitempty"`
	Date       string `json:"date,omitempty"`
	IpAddress  string `json:"ipAddress,omitempty"`
	FileName   string `json:"filename,omitempty"`
	Hostname   string `json:"hostname,omitempty"`
	RecordId   string `json:"recordId,omitempty"`
	Checksum   string `json:"checksum,omitempty"`
	MimeType   string `json:"mimeType,omitempty"`
	StatusCode int    `json:"statusCode,omitzero"`
	Size       int64  `json:"size,omitzero"`
	Type       string `json:"type,omitempty"`
	Offset     int64  `json:"offset,omitzero"`
}

func URL(wr gowarc.WarcRecord) string {
	return wr.WarcHeader().Get(gowarc.WarcTargetURI)
}

func Url(wr gowarc.WarcRecord) string {
	return URL(wr)
}

func Date(wr gowarc.WarcRecord) (time.Time, error) {
	return wr.WarcHeader().GetTime(gowarc.WarcDate)
}

func IPAddress(wr gowarc.WarcRecord) string {
	return wr.WarcHeader().Get(gowarc.WarcIPAddress)
}

func IpAddress(wr gowarc.WarcRecord) string {
	return IPAddress(wr)
}

func FileName(wr gowarc.WarcRecord) string {
	return wr.WarcHeader().Get(gowarc.WarcFilename)
}

// Hostname returns derived WHATWG-normalized metadata, never a replacement for the stored URI.
func Hostname(wr gowarc.WarcRecord) string {
	uri := wr.WarcHeader().Get(gowarc.WarcTargetURI)

	if url, err := url.Parse(uri); err == nil {
		return url.Hostname()
	}
	return ""
}

func RecordID(wr gowarc.WarcRecord) string {
	return wr.WarcHeader().GetId(gowarc.WarcRecordID)
}

func RecordId(wr gowarc.WarcRecord) string {
	return RecordID(wr)
}

func Checksum(wr gowarc.WarcRecord) string {
	return wr.WarcHeader().Get(gowarc.WarcBlockDigest)
}

// UnparsedHTTP reports encapsulated HTTP whose payload boundary cannot be
// verified. Revisit blocks have their own framing and are assessed separately.
func UnparsedHTTP(r gowarc.WarcRecord) bool {
	if b, ok := r.Block().(gowarc.HttpBlock); ok {
		_, response := b.(gowarc.HttpResponseBlock)
		return b.HttpHeader() == nil || (r.Type() == gowarc.Response && !response)
	}
	switch r.Type() {
	case gowarc.Response, gowarc.Request, gowarc.Resource, gowarc.Conversion, gowarc.Continuation:
		media, _, _ := strings.Cut(r.WarcHeader().Get(gowarc.ContentType), ";")
		return strings.EqualFold(strings.TrimSpace(media), gowarc.ApplicationHttp)
	}
	return false
}

func MIMEType(wr gowarc.WarcRecord) string {
	switch block := wr.Block().(type) {
	case gowarc.HttpResponseBlock:
		if block.HttpHeader() != nil {
			return block.HttpHeader().Get("Content-Type")
		}
	case gowarc.HttpRequestBlock:
		if block.HttpHeader() != nil {
			return block.HttpHeader().Get("Content-Type")
		}
	}
	return ""
}

func MimeType(wr gowarc.WarcRecord) string {
	return MIMEType(wr)
}

func StatusCode(wr gowarc.WarcRecord) int {
	if httpResponseBlock, ok := wr.Block().(gowarc.HttpResponseBlock); ok {
		return httpResponseBlock.HttpStatusCode()
	}
	return 0
}

// StoredBodyLength counts stored body bytes, including HTTP transfer framing and trailers.
func StoredBodyLength(r gowarc.WarcRecord) int64 {
	size := r.Block().Size()
	if b, ok := r.Block().(gowarc.ProtocolHeaderBlock); ok {
		size -= int64(len(b.ProtocolHeaderBytes()))
	}
	return size
}
