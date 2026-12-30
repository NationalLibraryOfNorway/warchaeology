// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package captures

import (
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testLine = `wrong 20200102030405 {"url":"https://example.com/","offset":0,"length":100,"filename":"a.warc.gz","extra":9007199254740993}`

func TestCollectionHTTP(t *testing.T) {
	h, e := New(t.Context(), Options{Directory: t.TempDir(), Prefix: "/api", ResultLimit: 1}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer testcheck.Close(t, h)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
		return w
	}
	if w := request("PUT", "/collections/a", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	for _, name := range []string{"one", "two"} {
		if w := request("PUT", "/api/collections/"+name, ""); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := request("POST", "/api/collections/one/cdx", testLine); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request("GET", "/api/collections/two/export", ""); w.Body.Len() != 0 {
		t.Fatal("collection leaked")
	}
	if w := request("GET", "/api/collections/one/cdx?url=https://example.com/", ""); !strings.Contains(w.Body.String(), "9007199254740993") {
		t.Fatal(w.Body.String())
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write([]byte(strings.Replace(testLine, `"offset":0`, `"offset":1`, 1)))
	_ = gz.Close()
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/api/collections/one/cdx", &compressed)
	r.Header.Set("Content-Encoding", "gzip")
	r.ContentLength = -1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w = request("GET", "/api/collections/one/cdx?urlkey=com,example)/", "")
	if w.Result().Trailer.Get("X-Cdx-Truncated") != "true" {
		t.Fatal(w.Result().Trailer)
	}
	w = request("POST", "/api/collections/one/cdx?badLines=skip", testLine+"\ninvalid")
	var response struct {
		Report string `json:"report"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &response); e != nil || response.Report == "" {
		t.Fatal(w.Body.String(), e)
	}
	if w = request("GET", response.Report, ""); !strings.Contains(w.Body.String(), `"line":2`) {
		t.Fatal(w.Body.String())
	}
	h.ReadOnly = true
	if w = request("POST", "/api/collections/one/delete", testLine); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w = request("PUT", "/api/collections/three", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
}
func TestConcurrentRetryAndDecodedLimit(t *testing.T) {
	h, e := New(t.Context(), Options{Directory: t.TempDir(), MaxBytes: int64(len(testLine))}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer testcheck.Close(t, h)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "PUT", "/collections/a", nil))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/collections/a/cdx", strings.NewReader(testLine)))
			if w.Code != http.StatusOK {
				t.Errorf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	wg.Wait()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/collections/a/export", nil))
	if strings.Count(w.Body.String(), "\n") != 1 {
		t.Fatal(w.Body.String())
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	_, _ = gz.Write([]byte(testLine + "\n" + testLine))
	_ = gz.Close()
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/collections/a/cdx", &b)
	r.Header.Set("Content-Encoding", "gzip")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		t.Fatal("decoded limit bypassed")
	}
}

func TestCollectionOverflowSortDirectory(t *testing.T) {
	opts := Options{Directory: t.TempDir(), TempDir: t.TempDir()}
	missing := filepath.Join(opts.Directory, "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, missing)
	}
	for _, create := range []bool{true, false} {
		h, err := New(t.Context(), opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer testcheck.Close(t, h)
			if create {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "PUT", "/collections/a", nil))
				if w.Code != http.StatusOK {
					t.Fatal(w.Body.String())
				}
				if err := h.dbs["a"].WriteCapture(t.Context(), &cdx.Capture{Ssu: "0-inline", Uri: "https://example.com/inline", Sts: timestamppb.Now()}); err != nil {
					t.Fatal(err)
				}
				for i := range 9 {
					c := &cdx.Capture{Ssu: "0" + strconv.Itoa(i) + strings.Repeat("x", 1<<20), Uri: "https://example.com/", Sts: timestamppb.Now()}
					if err := h.dbs["a"].WriteCapture(t.Context(), c); err != nil {
						t.Fatal(err)
					}
				}
			}
			count := 0
			err := h.dbs["a"].Scan(t.Context(), "", "", func(*cdx.Capture) error { count++; return nil })
			if err != nil || count != 10 {
				t.Fatalf("create=%v: scanned %d captures, error %v", create, count, err)
			}
		}()
	}
	// Reopen with an unusable sorter directory. Only the full scan needs to spill.
	opts.TempDir = missing
	opts.ReadOnly = true
	opts.SkipOverflowScans = true
	h, err := New(t.Context(), opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, h)
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/collections/a/cdx?urlkey=0&matchType=prefix", nil))
		return w
	}
	w := request()
	if w.Code != 200 || !strings.HasPrefix(w.Body.String(), "0-inline ") || strings.Count(w.Body.String(), "\n") != 1 || w.Header().Get("X-CDX-Overflow-Skipped") != "true" {
		t.Fatal("expected single inline result with coverage header")
	}
	h.SkipOverflowScans = false
	if w := request(); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), missing) {
		t.Fatal("expected spill failure from full scan", w.Code)
	}

}

func TestLegacyUploadQueryAndDelete(t *testing.T) {
	h, err := New(t.Context(), Options{Directory: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, h)
	req := func(method, path, body string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	req("PUT", "/collections/test", "")
	const mismatched = "example.com/search?__wb_method=post&q=cats 20250102030405 https://example.com/search text/html 200 - - - 40 2 test.warc"
	for _, path := range []string{"/collections/test/cdx", "/collections/test/delete"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(cdx.CDX11Legend+"\n"+mismatched)))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "line 2: cannot reconstruct legacy request key") {
			t.Errorf("%s: got %d with body %q", path, w.Code, w.Body.String())
		}
	}
	row := "producer-key 20250102030405 https://example.org/ text/html 200 - - - 40 2 test.warc"
	req("POST", "/collections/test/cdx", row+" 77 8 donor.warc")
	got := req("GET", "/collections/test/cdx?url=https://example.org/&output=cdx14", "")
	if !strings.HasPrefix(got, "org,example)/ ") || !strings.HasSuffix(got, " 77 8 donor.warc\n") {
		t.Fatal(got)
	}
	req("POST", "/collections/test/delete", cdx.CDX11Legend+"\n"+row)
	if got := req("GET", "/collections/test/cdx?url=https://example.org/", ""); got != "" {
		t.Fatal(got)
	}
	for _, format := range []string{"cdx11", "cdx14"} {
		for _, method := range []string{"POST", "PUT"} {
			const base = "/collections/test/cdx?url=https://example.org/?x=1"
			query := base + "&method=" + method + "&requestBody=x%3D1%26y%3D2&output=" + format
			req("POST", "/collections/test/cdx", `unused 20250102030405 {"url":"https://example.org/?x=1","method":"`+method+`","requestBody":"x=1&y=2","offset":"2","length":"40","filename":"test.warc"}`)
			export := req("GET", query, "")
			if export == "" {
				t.Fatal("missing capture", query)
			}
			req("POST", "/collections/test/delete", export)
			if got := req("GET", query, ""); got != "" {
				t.Fatal("legacy delete missed capture", got)
			}
			req("POST", "/collections/test/cdx", export)
			if got := req("GET", query, ""); got != export {
				t.Fatal("legacy upload changed identity", got)
			}
			req("POST", "/collections/test/delete", export)
		}
	}
}
