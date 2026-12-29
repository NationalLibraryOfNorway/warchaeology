// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdx

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestArchiveSchemeIngestAndQueryKeys(t *testing.T) {
	for _, tc := range []struct{ original, key string }{
		{"dns:Example.COM", "dns:example.com"},
		{"mailto:Person@Example.COM", "mailto:person@example.com"},
		{"WARCINFO:Foo%2541?B=2&A=1#F", "warcinfo:fooa?a=1&b=2"},
		{"DNS://Example.org/Path", "org,example)/path"},
		{"FILEDESC:Foo.arc.gz#F", "FILEDESC:Foo.arc.gz#F"},
	} {
		t.Run(tc.original, func(t *testing.T) {
			if got := CanonicalKey(tc.original); got != tc.key {
				t.Fatalf("canonical key = %q, want %q", got, tc.key)
			}
			// Submitted keys are not authoritative, and original URL evidence survives.
			line := fmt.Sprintf(`old-key 20200102030405 {"url":%q,"filename":"a.warc.gz","offset":0,"length":100}`, tc.original)
			capture, err := ParseIngestLine([]byte(line))
			if err != nil {
				t.Fatal(err)
			}
			if capture.GetSsu() != tc.key || capture.GetUri() != tc.original {
				t.Fatalf("ingested key/URL = %q / %q", capture.GetSsu(), capture.GetUri())
			}
			query, err := ParseQuery(url.Values{"url": {tc.original}})
			if err != nil || query.Key != capture.GetSsu() {
				t.Fatalf("query key = %q, error = %v", query.Key, err)
			}
		})
	}
}

func TestIngestValidationAndPostKeys(t *testing.T) {
	base := `ignored 20200102030405 {"url":"https://example.com/form","filename":"a","offset":9007199254740993,"length":"9223372036854775807","method":"POST","requestBody":"b=2&a=1","nested":{"n":9007199254740993}}`
	c, e := ParseIngestLine([]byte(base))
	if e != nil {
		t.Fatal(e)
	}
	q, e := ParseQuery(map[string][]string{"url": {"https://example.com/form"}, "method": {"POST"}, "requestBody": {"b=2&a=1"}})
	if e != nil || q.Key != c.GetSsu() {
		t.Fatalf("%s %s %v", q.Key, c.GetSsu(), e)
	}
	b, e := Line(c)
	if e != nil || !strings.Contains(string(b), "9007199254740993") {
		t.Fatal(string(b), e)
	}
	for _, line := range []string{strings.Replace(base, "20200102030405", "00000102030405", 1), strings.Replace(base, "20200102030405", "20200230030405", 1), strings.Replace(base, `"length":"9223372036854775807"`, `"length":"9223372036854775808"`, 1), strings.Replace(base, `"offset":9007199254740993`, `"offset":-1`, 1), strings.Replace(base, `"offset":9007199254740993`, `"offset":1.5`, 1), strings.Replace(base, `"method":"POST"`, `"method":"GET"`, 1), strings.Replace(base, "https://example.com/form", "http:///missing", 1), strings.Replace(base, "https://example.com/form", "not a url", 1), base + " {}", "com,example)/ 2020 http://example.com/ text/html 200 digest - - 100 0 a"} {
		if _, e = ParseIngestLine([]byte(line)); e == nil {
			t.Fatalf("accepted %s", line)
		}
	}
}

// Zipnum indexes may contain sparse rows. Location values that are present
// must survive parsing exactly, especially for offsets beyond float64 precision.
func TestParseLineSparseLocations(t *testing.T) {
	const prefix = "saved-key 20200102030405 "
	for _, tc := range []struct {
		object         string
		offset, length int64
		status         int32
	}{
		{`{}`, 0, 0, 0},
		{`{"offset":9007199254740993,"length":"42","status":200}`, 9007199254740993, 42, 200},
		{`{"offset":"1","length":"-","status":"-"}`, 1, -1, 0},
	} {
		c, err := ParseLine([]byte(prefix + tc.object))
		if err != nil {
			t.Fatal(err)
		}
		if c.GetSsu() != "saved-key" || string(c.GetExtraJson()) != tc.object || c.GetOffset() != tc.offset || c.GetRle() != tc.length || c.GetHsc() != tc.status {
			t.Errorf("parse %s: %v", tc.object, c)
		}
	}
	for _, object := range []string{`{"offset":"oops"}`, `{"offset":9223372036854775808}`, `{"length":1.5}`, `{"status":1000}`} {
		if _, err := ParseLine([]byte(prefix + object)); err == nil {
			t.Errorf("accepted %s", object)
		}
	}
}

func TestIngestRejectsAmbiguousMetadata(t *testing.T) {
	for _, extra := range []string{`"offset":20`, "\"extra\":\"\xff\""} {
		row := `key 20200102030405 {"url":"https://example.org/","filename":"a","length":1,"offset":10,` + extra + "}"
		if _, err := ParseIngestLine([]byte(row)); err == nil {
			t.Errorf("accepted %q", row)
		}
	}
}

func TestBinaryRequestPrefix(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 3059, 3060, 3061, 3062, 3063, 3064, 1 << 20} {
		body := strings.Repeat("x", n)
		got, err := RequestQuery("application/octet-stream", strconv.Itoa(n), strings.NewReader(body))
		expected := "__wb_post_data=" + base64.StdEncoding.EncodeToString([]byte(body))
		if err != nil || got != expected[:min(len(expected), 4096)] {
			t.Fatalf("size %d: wrong key, error %v", n, err)
		}
	}
	failure := errors.New("body error")
	_, err := RequestQuery("application/octet-stream", "10000", io.MultiReader(strings.NewReader(strings.Repeat("x", 5000)), iotest.ErrReader(failure)))
	if !errors.Is(err, failure) {
		t.Fatalf("lost trailing read error: %v", err)
	}
}

func BenchmarkBinaryRequestQuery(b *testing.B) {
	for _, size := range []int{4096, 16 << 20} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			body := strings.Repeat("x", size)
			length := strconv.Itoa(size)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := RequestQuery("application/octet-stream", length, strings.NewReader(body)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestFragmentPostKey(t *testing.T) {
	key, err := CaptureURLKey("https://example.com/form#section", "POST", "a=1")
	if err != nil || key != "com,example)/form?__wb_method=post&a=1" {
		t.Fatalf("key %q, error %v", key, err)
	}
}

func TestLargeStructuredRequestQuery(t *testing.T) {
	value := strings.Repeat(" ", 1<<20)
	body := "--test\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n" + value + "\r\n--test--\r\n"
	r := strings.NewReader(body)
	got, err := RequestQuery("multipart/form-data; boundary=test", strconv.Itoa(len(body)), r)
	if err != nil || got != "file="+strings.Repeat("+", 4091) || r.Len() != 0 {
		t.Fatalf("multipart length %d, unread %d, error %v", len(got), r.Len(), err)
	}
	got, err = RequestQuery("text/plain", strconv.Itoa(len(value)), strings.NewReader(value))
	if err != nil || got != fmt.Sprintf("__wb_post_sha256=%x", sha256.Sum256([]byte(value))) {
		t.Fatalf("oversized text key %q, error %v", got, err)
	}
}

func TestRequestMetadataUnparseableHeaders(t *testing.T) {
	for _, method := range []string{"POST", "PUT"} {
		b := gowarc.NewRecordBuilder(gowarc.Request)
		b.AddWarcHeader(gowarc.ContentType, "application/http; msgtype=request")
		if _, err := fmt.Fprintf(b, "%s / HTTP/1.1\r\ninvalid header\r\n\r\nbody", method); err != nil {
			t.Fatal(err)
		}
		record, _, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, record)
		if h := record.Block().(gowarc.HttpRequestBlock).HttpHeader(); h != nil {
			t.Fatal("fixture produced parsed headers")
		}
		if _, _, err := RequestMetadata(gowarc.Record{WarcRecord: record}); err == nil || !strings.Contains(err.Error(), "invalid HTTP request headers") {
			t.Fatalf("%s: %v", method, err)
		}
	}
}

func TestCaptureResponseHeaders(t *testing.T) {
	for _, tc := range []struct {
		statusLine string
		malformed  bool
	}{{"HTTP/1.1 200 OK", false}, {"HTTP/1.1 bad OK", true}} {
		b := gowarc.NewRecordBuilder(gowarc.Response)
		b.AddWarcHeader(gowarc.ContentType, "application/http; msgtype=response")
		b.AddWarcHeader(gowarc.WarcDate, "2021-01-02T03:04:05Z")
		b.AddWarcHeader(gowarc.WarcTargetURI, "https://example.org/")
		if _, err := fmt.Fprintf(b, "%s\r\n\r\nbody", tc.statusLine); err != nil {
			t.Fatal(err)
		}
		record, _, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		defer testcheck.Close(t, record)
		headers := record.Block().(gowarc.HttpResponseBlock).HttpHeader()
		if (headers == nil) != tc.malformed {
			t.Fatalf("unexpected parsed headers for %q", tc.statusLine)
		}
		c, err := NewCapture(gowarc.Record{WarcRecord: record, Position: gowarc.Position{Space: gowarc.Physical}}, "test.warc", "test.warc")
		if tc.malformed {
			if err == nil || !strings.Contains(err.Error(), "invalid HTTP response headers") {
				t.Fatalf("unexpected capture error: %v", err)
			}
		} else if err != nil || c.GetHsc() != 200 || c.GetMct() != "" {
			t.Fatalf("response without Content-Type: %v, %v", c, err)
		}
	}
}

func TestRejectNonphysicalCapture(t *testing.T) {
	for _, space := range []gowarc.OffsetSpace{gowarc.Unknown, gowarc.Uncompressed} {
		rec := gowarc.Record{Position: gowarc.Position{Space: space}}
		if _, err := NewCapture(rec, "input", "input.warc.gz"); err == nil {
			t.Fatalf("accepted position space %v", space)
		}
	}
}
