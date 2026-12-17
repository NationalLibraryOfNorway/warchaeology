// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import "testing"

func TestLegacyLineRejectsUnreadableFields(t *testing.T) {
	var decoder RowDecoder
	c, err := decoder.Decode([]byte("key 20250102030405 https://example.org/ - - - - - 1 0 a.warc"), false)
	if err != nil {
		t.Fatal(err)
	}
	for field, value := range map[string]string{"url": "-", "filename": "", "orig.offset": "-1", "orig.length": "invalid"} {
		fields, err := CDXJProperties(c)
		if err != nil {
			t.Fatal(err)
		}
		fields[field] = value
		if _, err := LegacyLine(c, fields, "cdx14"); err == nil {
			t.Errorf("accepted %s=%q", field, value)
		}
	}
}

func TestLegacyRequestIdentity(t *testing.T) {
	const original = "https://example.org/?__wb_method=post"
	for _, tc := range []struct {
		key     string
		wantErr bool
	}{
		{CanonicalKey(original), false}, // A real URL parameter on a GET.
		{"org,example)/?__wb_method=post&__wb_method=post&__wb_method=put", true},
		{"org,other)/?__wb_method=post&__wb_method=put", true},
	} {
		var decoder RowDecoder
		row := tc.key + " 20250102030405 " + original + " - - - - - 1 0 a.warc"
		c, err := decoder.Decode([]byte(row), true)
		if (err != nil) != tc.wantErr {
			t.Fatalf("key %q: %v", tc.key, err)
		}
		if err == nil && (c.GetMethod() != "" || c.GetSsu() != tc.key) {
			t.Fatalf("changed GET identity: method %q key %q", c.GetMethod(), c.GetSsu())
		}
	}
}
