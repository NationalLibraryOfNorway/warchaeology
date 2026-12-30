// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"errors"
	"testing"

	"github.com/nationallibraryofnorway/gowarc/v7"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	archivefs "github.com/nationallibraryofnorway/warchaeology/v10/internal/fs"
)

func TestUnsupportedSourceRoot(t *testing.T) {
	for _, root := range []string{"ftp://archive.example/", "ftp+account://reader@archive.example/"} {
		locator, err := filewalker.MemberLocator([]string{root}, "/input.warc")
		if err != nil {
			t.Fatal(err)
		}
		container, err := sourceContainer(locator)
		if !errors.Is(err, archivefs.ErrUnsupportedFilesystem) || container != nil {
			t.Fatalf("%s: container %v, error %v", root, container, err)
		}
		if _, err := filewalker.OpenSource(locator); !errors.Is(err, archivefs.ErrUnsupportedFilesystem) {
			t.Fatalf("opened unsupported root %s: %v", root, err)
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
