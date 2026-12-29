// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warctest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

var Payload = strings.Repeat("archival payload\n", 400)

func Response(t *testing.T, id, date string) gowarc.WarcRecord {
	t.Helper()
	return ResponseWithPayload(t, id, date, Payload)
}

func ResponseWithPayload(t *testing.T, id, date, payload string) gowarc.WarcRecord {
	t.Helper()
	b := gowarc.NewRecordBuilder(gowarc.Response, gowarc.WithAddMissingDigest(true))
	b.AddWarcHeader(gowarc.WarcRecordID, "<urn:uuid:"+id+">")
	b.AddWarcHeader(gowarc.WarcDate, date)
	b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/"+id)
	b.AddWarcHeader(gowarc.ContentType, "application/http; msgtype=response")
	if _, err := fmt.Fprintf(b, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nX-Capture: %s\r\nContent-Length: %d\r\n\r\n%s", id, len(payload), payload); err != nil {
		t.Fatal(err)
	}
	wr, _, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wr.Close() })
	return wr
}

func Revisit(t *testing.T, id, date string, target gowarc.WarcRecord) gowarc.WarcRecord {
	t.Helper()
	original := Response(t, id, date)
	ref := &gowarc.RevisitRef{
		Profile:        gowarc.ProfileIdenticalPayloadDigestV1_1,
		TargetRecordId: target.RecordId(),
		TargetUri:      target.WarcHeader().Get(gowarc.WarcTargetURI),
		TargetDate:     target.WarcHeader().Get(gowarc.WarcDate),
	}
	wr, err := original.ToRevisitRecord(ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wr.Close() })
	return wr
}

func File(t *testing.T, records ...gowarc.WarcRecord) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.warc")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, wr := range records {
		if _, err := gowarc.WriteRecord(f, wr); err != nil {
			t.Fatal(err)
		}
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func Resource(t *testing.T, id, contentType, block string) gowarc.WarcRecord {
	t.Helper()
	b := gowarc.NewRecordBuilder(gowarc.Resource, gowarc.WithAddMissingDigest(true))
	b.AddWarcHeader(gowarc.WarcRecordID, "<urn:uuid:"+id+">")
	b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/"+id)
	b.AddWarcHeader(gowarc.WarcDate, "2022-01-01T00:00:00Z")
	b.AddWarcHeader(gowarc.ContentType, contentType)
	if _, err := b.WriteString(block); err != nil {
		t.Fatal(err)
	}
	r, _, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testcheck.Close(t, r) })
	return r
}
