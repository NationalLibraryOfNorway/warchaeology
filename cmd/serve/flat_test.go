// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package serve

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/testcheck"
)

func TestFlatArchiveReplay(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nested/a.warc", "donor.warc", "unlisted.warc"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("0123456789"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside.warc")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.warc")); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "index.cdx")
	var rows strings.Builder
	for _, name := range []string{"nested/a.warc", "../outside.warc", "link.warc", "missing.warc"} {
		key := strings.Split(name, ".")[0]
		if name == "../outside.warc" {
			key = "escape"
		}
		rows.WriteString(key + " 20251102030405 https://example.org/ text/html 200 - - - 4 2 " + name + " 3 5 donor.warc\n")
	}
	rows.WriteString("healthy 20251102030405 https://example.org/ text/html 200 - - - 4 2 nested/a.warc - - -\n")
	lines := strings.Split(strings.TrimSpace(rows.String()), "\n")
	slices.Sort(lines)
	if err := os.WriteFile(index, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := cdx.OpenFlat(index)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, reader)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, root)
	newHandler := func() http.Handler {
		t.Helper()
		handler, err := (&ServeOptions{}).flatHandler(t.Context(), reader, root)
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	h := newHandler()
	request := func(method, path, span string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if span != "" {
			req.Header.Set("Range", span)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	lookup := request("GET", "/archives/cdx?urlkey=nested/a&output=cdx14", "")
	cols := strings.Fields(lookup.Body.String())
	if lookup.Code != 200 || len(cols) != 14 {
		t.Fatal(lookup.Code, lookup.Body.String())
	}
	// A separate instance has never served the query that issued these URLs.
	h = newHandler()
	for _, tc := range []struct{ file, span, want string }{{cols[10], "bytes=2-5", "2345"}, {cols[13], "bytes=5-7", "567"}} {
		url := "/archives/" + tc.file
		if r := request("GET", url, tc.span); r.Code != 206 || r.Body.String() != tc.want {
			t.Fatal(r.Code, r.Body.String())
		}
		if r := request("HEAD", url, ""); r.Code != 200 || r.Body.Len() != 0 {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	unlisted, err := os.Stat(filepath.Join(dir, "unlisted.warc"))
	if err != nil {
		t.Fatal(err)
	}
	unlistedURL := "/archives/" + flatArchiveID("unlisted.warc") + "/" + flatGeneration(unlisted) + "/capture.warc"
	if r := request("GET", unlistedURL, ""); r.Code != http.StatusNotFound {
		t.Fatal("unexpected response for unlisted WARC", r.Code)
	}
	for _, key := range []string{"escape", "link", "missing"} {
		if r := request("GET", "/archives/cdx?urlkey="+key, ""); r.Code < 400 {
			t.Fatal(key, r.Code, r.Body.String())
		}
	}
	h = newHandler()
	donor := filepath.Join(dir, "donor.warc")
	st, err := os.Stat(donor)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement")
	if err := os.WriteFile(replacement, []byte("abcdefghij"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "missing.warc"), []byte("late"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := request("GET", "/archives/cdx?urlkey=missing", ""); r.Code < 400 {
		t.Errorf("issued late WARC: %s", r.Body.String())
	}
	h = newHandler()
	if err := os.Rename(replacement, donor); err != nil {
		t.Fatal(err)
	}
	if r := request("GET", "/archives/cdx?urlkey=nested/a", ""); r.Code < 400 {
		t.Errorf("issued changed donor: %s", r.Body.String())
	}
	if r := request("GET", "/archives/cdx?urlkey=healthy", ""); r.Code != 200 || !strings.Contains(r.Body.String(), cols[10]) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request("GET", "/archives/"+cols[10], "bytes=2-5"); r.Code != 206 || r.Body.String() != "2345" {
		t.Fatal(r.Code, r.Body.String())
	}

	if r := request("GET", "/archives/"+cols[13], "bytes=5-7"); r.Code != http.StatusGone {
		t.Fatal(r.Code)
	}
	if r := request("GET", "/ready", ""); r.Code != http.StatusOK {
		t.Fatal("ready before index change", r.Code)
	}
	if err := os.Truncate(index, 0); err != nil {
		t.Fatal(err)
	}
	if r := request("GET", "/ready", ""); r.Code != http.StatusServiceUnavailable {
		t.Fatal("ready after index truncation", r.Code)
	}
	// Windows prevents removal while the server holds the index open.
	if runtime.GOOS != "windows" {
		if err := os.Remove(index); err != nil {
			t.Fatal(err)
		}
		if r := request("GET", "/ready", ""); r.Code != http.StatusServiceUnavailable {
			t.Fatal("ready after index removal", r.Code)
		}
	}
}

func TestFlatLegacyPostRoundTrip(t *testing.T) {
	const row = "org,example)/?__wb_method=post&x=1 20220101000000 https://example.org/ text/plain 200 - - - 12 0 a.warc"
	path := filepath.Join(t.TempDir(), "index.cdx")
	if err := os.WriteFile(path, []byte(row), 0600); err != nil {
		t.Fatal(err)
	}
	idx, err := cdx.OpenFlat(path)
	if err != nil {
		t.Fatal(err)
	}
	defer testcheck.Close(t, idx)
	h, err := (&ServeOptions{}).flatHandler(t.Context(), idx, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/cdx?url=https://example.org/&method=POST&requestBody=x%3D1", nil))
	c, err := cdx.ParseIngestLine(w.Body.Bytes())
	if err != nil || c.GetMethod() != "POST" || c.GetRequestBody() != "x=1" || c.GetSsu() != strings.Fields(row)[0] {
		t.Fatal(c, err)
	}
}

func TestFlatLegacyRequestWithProducerKey(t *testing.T) {
	const key = "example.com/search?__wb_method=post&q=cats"
	const prefix = key + " 20250102030405 "
	const row = prefix + "https://example.com/search text/html 200 - - - 40 2 test.warc"
	const fields = `"filename":"test.warc","length":"40","mime":"text/html","offset":"2"`
	for _, tc := range []struct {
		format, legend, donorColumns, donorFields string
	}{
		{format: "cdx11", legend: cdx.CDX11Legend + "\n"},
		{format: "cdx14", donorColumns: " 77 8 donor.warc", donorFields: `,"orig.filename":"donor.warc","orig.length":"77","orig.offset":"8"`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.cdx")
			if err := os.WriteFile(path, []byte(tc.legend+row+tc.donorColumns+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			idx, err := cdx.OpenFlat(path)
			if err != nil {
				t.Fatal(err)
			}
			defer testcheck.Close(t, idx)
			h, err := (&ServeOptions{}).flatHandler(t.Context(), idx, nil)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cdx?urlkey="+url.QueryEscape(key), nil))
			want := prefix + "{" + fields + tc.donorFields + `,"status":"200","url":"https://example.com/search"}` + "\n"
			if w.Code != http.StatusOK || w.Body.String() != want {
				t.Fatalf("got %d with body %q, want 200 with body %q", w.Code, w.Body.String(), want)
			}
		})
	}
}
