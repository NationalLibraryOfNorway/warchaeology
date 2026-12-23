// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package badgeropts

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func TestProductionDefaults(t *testing.T) {
	checkOptions(t, defaults("dir", false), badger.DefaultOptions("dir"))
}

func checkOptions(t *testing.T, got, want badger.Options) {
	t.Helper()
	// Each default logger has its own output function.
	if got.Logger == nil || !reflect.DeepEqual(got.WithLogger(nil), want.WithLogger(nil)) {
		t.Fatalf("Badger options differ: got %+v, want %+v", got, want)
	}
}

// Check all platforms and build tags, including code outside this test binary.
func TestCentralizedDefaults(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "vendor", "dist", "testdata", "badgeropts":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if ast.IsGenerated(f) {
			return nil
		}
		for _, imp := range f.Imports {
			pkg, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if pkg != "github.com/dgraph-io/badger/v4" {
				continue
			}
			name := "badger"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name == "." {
				t.Errorf("%s: avoid dot imports of Badger", path)
			}
			for sel := range ast.Preorder(f) {
				s, ok := sel.(*ast.SelectorExpr)
				if !ok || s.Sel.Name != "DefaultOptions" {
					continue
				}
				if id, ok := s.X.(*ast.Ident); ok && id.Name == name {
					t.Errorf("%s: use badgeropts.DefaultOptions", fset.Position(s.Pos()))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
