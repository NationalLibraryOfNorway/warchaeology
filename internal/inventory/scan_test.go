// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v6"

	"github.com/nationallibraryofnorway/warchaeology/v5/internal/filewalker"
)

func TestFTPSourceHasNoLocalContainer(t *testing.T) {
	for _, root := range []string{"ftp://archive.example/", "ftp+account://reader@archive.example/"} {
		locator, err := filewalker.MemberLocator([]string{root}, "/input.warc")
		if err != nil {
			t.Fatal(err)
		}
		container, err := sourceContainer(locator)
		if err != nil || container != nil {
			t.Fatalf("%s: container %v, error %v", root, container, err)
		}
	}
}

func TestReferenceURI(t *testing.T) {
	const uri = "https://EXAMPLE.org/a%2Fb?q=1"
	for _, tc := range []struct {
		v           *gowarc.WarcVersion
		value, want string
	}{
		{gowarc.V1_0, "<" + uri + ">", uri},
		{gowarc.V1_0, uri, uri},
		{gowarc.V1_0, "<" + uri, "<" + uri},
		{gowarc.V1_1, "<" + uri + ">", "<" + uri + ">"},
	} {
		if got := referenceURI(tc.v, tc.value); got != tc.want {
			t.Errorf("%s %q: got %q", tc.v, tc.value, got)
		}
	}
}
