// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdx

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx/schema"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
	"github.com/nationallibraryofnorway/whatwg-url/surt"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Capture is shared by all exports and database backends. Source and Offset
// identify the reopenable source position; Filename is the public replay name.
type Capture = schema.Cdx

type Sink interface {
	WriteCapture(context.Context, *Capture) error
	Flush(context.Context) error
	Close() error
}

func CanonicalKey(raw string) string {
	key, err := surt.String(raw)
	if err != nil {
		key = raw
	}
	// CDXJ reserves literal spaces for column separators.
	return strings.ReplaceAll(key, " ", "%20")
}

// ErrMetadata identifies unusable record fields after successful archive framing.
var ErrMetadata = errors.New("invalid capture metadata")

// CaptureFromWARCHeaders identifies a record without interpreting its block.
func CaptureFromWARCHeaders(rec gowarc.Record, source, filename string) (*Capture, error) {
	offset, size, ok := rec.PhysicalRange()
	if !ok {
		return nil, errors.New("capture requires physical file coordinates")
	}
	wr := rec.WarcRecord
	h := wr.WarcHeader()
	t, err := h.GetTime(gowarc.WarcDate)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMetadata, err)
	}
	c := &Capture{
		Uri:      h.Get(gowarc.WarcTargetURI),
		Sts:      timestamppb.New(t),
		Srt:      wr.Type().String(),
		Rid:      wr.RecordId(),
		Rct:      h.GetId(gowarc.WarcConcurrentTo),
		Rle:      size,
		Offset:   offset,
		Source:   source,
		Filename: filename,
		Dig:      h.Get(gowarc.WarcPayloadDigest),
		Mct:      h.Get(gowarc.ContentType),
	}
	c.Ref = "warcfile:" + source + "#" + strconv.FormatInt(rec.Offset, 10)
	c.Ssu = CanonicalKey(c.GetUri())
	c.Cle, _ = h.GetInt64(gowarc.ContentLength)
	return c, nil
}

func NewCapture(rec gowarc.Record, source, filename string) (*Capture, error) {
	c, err := CaptureFromWARCHeaders(rec, source, filename)
	if err != nil {
		return nil, err
	}
	wr := rec.WarcRecord
	h := wr.WarcHeader()
	c.Ple = max(0, c.Cle)
	if b, ok := wr.Block().(gowarc.HttpBlock); ok {
		// Measuring or hashing an uncached request would consume the POST body
		// before RequestMetadata can extract its query.
		if wr.Type() == gowarc.Request {
			if err := b.Cache(); err != nil {
				return nil, err
			}
		}
		if c.Dig != "" {
			c.Ple = b.PayloadLength()
			if c.Ple < 0 {
				return nil, fmt.Errorf("%w: invalid HTTP payload framing in record %s", ErrMetadata, c.Rid)
			}
		}
	} else if wr.Block().IsCached() {
		c.Ple = wr.Block().Size()
	}
	if b, ok := wr.Block().(gowarc.HttpResponseBlock); ok {
		headers := b.HttpHeader()
		if headers == nil {
			return nil, fmt.Errorf("%w: invalid HTTP response headers in record %s", ErrMetadata, c.Rid)
		}
		c.Hsc = int32(b.HttpStatusCode())
		c.Mct = headers.Get("Content-Type")
	}
	if wr.Type() == gowarc.Revisit {
		c.Ple = 0
		c.Mct = "warc/revisit"
		c.Hsc = RevisitStatus(wr)
		c.Roi = h.GetId(gowarc.WarcRefersTo)
		c.Rou = h.Get(gowarc.WarcRefersToTargetURI)
		if dt, e := h.GetTime(gowarc.WarcRefersToDate); e == nil {
			c.Rod = timestamppb.New(dt)
		}
	}
	c.Mct = MediaType(c.GetMct())
	if c.GetDig() == "" && wr.Type() != gowarc.Revisit {
		var r io.Reader
		if b, ok := wr.Block().(gowarc.PayloadBlock); ok {
			r, err = b.PayloadBytes()
		} else {
			r, err = wr.Block().RawBytes()
		}
		if err != nil {
			return nil, err
		}
		hash := sha1.New()
		if c.Ple, err = io.Copy(hash, r); err != nil {
			return nil, err
		}
		c.Dig = "sha1:" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash.Sum(nil))
	}
	return c, nil
}

// RevisitStatus returns zero for a revisit without parseable HTTP headers.
func RevisitStatus(record gowarc.WarcRecord) int32 {
	status, _ := RevisitResponse(record)
	return status
}

// RevisitResponse reads the stored HTTP status and headers from a revisit.
func RevisitResponse(record gowarc.WarcRecord) (int32, http.Header) {
	if r, err := record.Block().RawBytes(); err == nil {
		if response, err := http.ReadResponse(bufio.NewReader(r), nil); err == nil {
			_ = response.Body.Close()
			return int32(response.StatusCode), response.Header
		}
	}
	return 0, nil
}

func MediaType(contentType string) string {
	if i := strings.IndexAny(contentType, "; \t\r\n"); i >= 0 {
		return contentType[:i]
	}
	return contentType
}

// CDXJFields holds a wire object, including arbitrary producer-defined JSON values.
type CDXJFields map[string]any

// ArchiveFilenames are the capture and optional donor names exposed to replay clients.
type ArchiveFilenames struct {
	Capture  string
	Original string
}

// Filenames extracts string locations without changing missing or non-string properties.
func (fields CDXJFields) Filenames() ArchiveFilenames {
	capture, _ := fields["filename"].(string)
	original, _ := fields["orig.filename"].(string)
	return ArchiveFilenames{Capture: capture, Original: original}
}

// CDXJProperties builds the CDXJ object for output and field selection. Replay rows
// retain their complete wire object (identified by the url field). Other captures
// combine their extension fields with values from the typed protobuf record.
func CDXJProperties(c *Capture) (CDXJFields, error) {
	m := make(CDXJFields)
	if len(c.GetExtraJson()) > 0 {
		if err := json.Unmarshal(c.GetExtraJson(), &m, exactNumbers); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, fmt.Errorf("expected CDXJ property object")
		}
		if _, complete := m["url"]; complete {
			return m, nil
		}
	}
	m["url"] = c.GetUri()
	if c.GetMct() != "" {
		m["mime"] = c.GetMct()
	}
	if c.GetHsc() != 0 {
		m["status"] = strconv.Itoa(int(c.GetHsc()))
	}
	if c.GetDig() != "" {
		m["digest"] = c.GetDig()
	}
	m["length"] = strconv.FormatInt(c.GetRle(), 10)
	if c.GetRle() < 0 {
		m["length"] = "-"
	}
	m["offset"] = strconv.FormatInt(c.GetOffset(), 10)
	m["filename"] = c.GetFilename()
	if c.GetMethod() != "" {
		m["method"] = c.GetMethod()
		m["requestBody"] = c.GetRequestBody()
	}
	return m, nil
}

func Line(c *Capture) ([]byte, error) {
	m, err := CDXJProperties(c)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	return []byte(c.GetSsu() + " " + timestamp.Format14(c.GetSts().AsTime()) + " " + string(b)), nil
}
