// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdx

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
)

const cdx11Codes = "N b a m s k r M S V g"
const CDX11Legend = " CDX " + cdx11Codes

var legacyFields = []string{"url", "mime", "status", "digest", "redirect", "robotflags", "length", "offset", "filename", "orig.length", "orig.offset", "orig.filename"}

func IsIndexFile(path string) bool {
	name := strings.TrimSuffix(strings.ToLower(path), ".gz")
	return strings.HasSuffix(name, ".cdxj") || strings.HasSuffix(name, ".cdx")
}

func IsLegacy(format string) bool { return format == "cdx11" || format == "cdx14" }

// RowDecoder retains the delimiter and column count declared by the file legend.
type RowDecoder struct {
	delimiter      byte
	columns        int
	recoverRequest bool
}

func (d RowDecoder) Delimiter() byte {
	if d.delimiter == 0 {
		return ' '
	}
	return d.delimiter
}

// Decode returns a nil capture for a legend. Uploads canonicalize the original
// URL; file queries and conversions retain the producer's key.
func (d *RowDecoder) Decode(line []byte, upload bool) (*Capture, error) {
	if len(line) > 4 && string(line[1:4]) == "CDX" && line[4] == line[0] {
		legend := strings.Split(string(line[5:]), string(line[0]))
		codes := strings.Join(legend, " ")
		if codes != cdx11Codes && codes != cdx11Codes+" S V g" {
			return nil, fmt.Errorf("unsupported CDX legend %q", line)
		}
		d.delimiter = line[0]
		d.columns = len(legend)
		return nil, nil
	}
	sep := []byte{d.Delimiter()}
	parts := bytes.SplitN(line, sep, 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("expected CDX key, timestamp and fields")
	}
	if d.columns == 0 && bytes.HasPrefix(bytes.TrimSpace(parts[2]), []byte("{")) {
		if upload {
			return ParseIngestLine(line)
		}
		return ParseReplayLine(line)
	}
	cols := strings.Split(string(line), string(sep))
	if (len(cols) != 11 && len(cols) != 14) || (d.columns != 0 && d.columns != len(cols)) {
		return nil, fmt.Errorf("expected 11 or 14 CDX columns, got %d", len(cols))
	}
	m := make(map[string]string)
	for i, v := range cols[2:] {
		k := legacyFields[i]
		if err := validateLegacyField(k, v); err != nil {
			return nil, err
		}
		if v == "-" && k != "length" {
			continue
		}
		m[k] = v
	}
	obj, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	row := []byte(cols[0] + " " + cols[1] + " " + string(obj))
	mode := replayRow
	if upload {
		mode = ingestRow
	}
	c, err := parseCaptureLine(row, mode)
	if err == nil && (upload || d.recoverRequest) {
		err = recoverLegacyRequest(c, cols[0], upload)
		if err == nil && !upload && c.GetMethod() != "" {
			m["method"], m["requestBody"] = c.GetMethod(), c.GetRequestBody()
			c.ExtraJson, err = json.Marshal(m, json.Deterministic(true))
		}
	}
	return c, err
}

// Legacy rows carry POST and PUT identity only in the canonical query. Remove
// the original URL's parameters (including duplicates) and verify the result
// with the same key builder used for CDXJ uploads. Standalone reads keep the
// decoded row when the producer's key cannot be reproduced.
func recoverLegacyRequest(c *Capture, stored string, upload bool) error {
	_, query, _ := strings.Cut(stored, "?")
	if !strings.Contains(strings.ToLower(query), "__wb_method=") {
		return nil
	}
	originalKey := CanonicalKey(c.GetUri())
	if stored == originalKey {
		return nil
	}
	original := make(map[string]int)
	if _, q, ok := strings.Cut(originalKey, "?"); ok {
		for param := range strings.SplitSeq(q, "&") {
			original[param]++
		}
	}
	var method string
	var body []string
	for param := range strings.SplitSeq(query, "&") {
		if original[param] > 0 {
			original[param]--
			continue
		}
		name, value, _ := strings.Cut(param, "=")
		if !strings.EqualFold(name, "__wb_method") {
			body = append(body, param)
			continue
		}
		if method != "" || (!strings.EqualFold(value, "POST") && !strings.EqualFold(value, "PUT")) {
			return fmt.Errorf("ambiguous legacy request method; supply CDXJ request metadata")
		}
		method = strings.ToUpper(value)
	}
	if method == "" {
		return nil
	}
	requestBody := strings.Join(body, "&")
	if requestKey(c.GetUri(), method, requestBody) != stored {
		if upload {
			return fmt.Errorf("cannot reconstruct legacy request key; supply CDXJ request metadata")
		}
		return nil
	}
	c.Ssu = stored
	c.Method = method
	c.RequestBody = requestBody
	return nil
}

func validateLegacyField(key, value string) error {
	if value == "" {
		return fmt.Errorf("empty CDX column %s", key)
	}
	if value == "-" {
		switch key {
		case "url", "filename", "offset":
			return fmt.Errorf("missing CDX %s", key)
		}
		return nil
	}
	switch key {
	case "offset", "length", "orig.offset", "orig.length", "status":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 || (key == "status" && n > 999) {
			return fmt.Errorf("invalid %s", key)
		}
	}
	return nil
}

// LegacyLine renders the supported CDXJ properties in legacy column order.
func LegacyLine(c *Capture, m CDXJFields, format string) ([]byte, error) {
	fields := legacyFields
	if format == "cdx11" {
		fields = fields[:9]
	}
	if c.GetSsu() == "" || strings.ContainsFunc(c.GetSsu(), unicode.IsControl) {
		return nil, fmt.Errorf("invalid stored URL key")
	}
	columns := []string{c.GetSsu(), timestamp.Format14(c.GetSts().AsTime())}
	for _, key := range fields {
		v := m[key]
		if key == "redirect" && v == nil {
			v = m["redirecturl"]
		}
		text := "-"
		switch x := v.(type) {
		case nil:
		case string:
			if x != "" {
				text = x
			}
		case jsontext.Value:
			text = string(x)
		default:
			return nil, fmt.Errorf("invalid CDX field %s", key)
		}
		if key == "digest" && strings.HasPrefix(strings.ToLower(text), "sha1:") {
			text = text[5:]
		}
		if err := validateLegacyField(key, text); err != nil {
			return nil, err
		}
		columns = append(columns, text)
	}
	for _, v := range columns {
		if strings.ContainsAny(v, " \t\r\n\x00") {
			return nil, fmt.Errorf("cannot represent %q in a space-delimited CDX row", v)
		}
	}
	return []byte(strings.Join(columns, " ")), nil
}
