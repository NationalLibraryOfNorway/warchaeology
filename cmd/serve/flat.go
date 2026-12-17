// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package serve

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	cdx "github.com/nationallibraryofnorway/warchaeology/v5/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/server/archiveapi"
)

func (o *ServeOptions) runFlat(ctx context.Context) (err error) {
	idx, err := cdx.OpenFlat(o.flatPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	var root *os.Root
	if o.warcRoot != "" {
		root, err = os.OpenRoot(o.warcRoot)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, root.Close()) }()
	}
	handler, err := o.flatHandler(ctx, idx, root)
	if err != nil {
		return err
	}
	return run(ctx, o.address, http.StripPrefix(o.prefix, handler), nil)
}

func (o *ServeOptions) flatHandler(ctx context.Context, idx *cdx.FlatIndex, root *os.Root) (http.Handler, error) {
	mux := http.NewServeMux()
	opts := cdx.HTTPQueryOptions{ScanLimit: o.httpOptions.ScanLimit, ResultLimit: o.httpOptions.ResultLimit}
	if opts.ScanLimit == 0 {
		opts.ScanLimit = 10000
	}
	if opts.ResultLimit == 0 {
		opts.ResultLimit = 10000
	}
	mux.HandleFunc("GET /cdx", directCDX(opts.Handler(idx)))
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	mux.HandleFunc("GET /health", ok)
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if err := idx.Check(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		ok(w, r)
	})
	if root != nil {
		archives, err := indexFlatArchives(ctx, idx, root)
		if err != nil {
			return nil, err
		}
		opts.ResolveFilenames = archives.resolveFilenames
		mux.HandleFunc("GET /archives/cdx", directCDX(opts.Handler(idx)))
		mux.HandleFunc("GET /archives/{id}/{generation}/{name}", archives.serve)
	}
	return mux, nil
}

// The immutable membership map lets any server with the same index resolve
// an archive URL. Only names referenced by a capture or a donor are eligible.
type flatArchives struct {
	root  *os.Root
	files map[string]*registeredWARC
}

type registeredWARC struct {
	name string
	info os.FileInfo
}

func flatArchiveID(name string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
}

func indexFlatArchives(ctx context.Context, idx *cdx.FlatIndex, root *os.Root) (*flatArchives, error) {
	a := &flatArchives{root: root, files: make(map[string]*registeredWARC)}
	err := idx.Scan(ctx, "", "", func(c *cdx.Capture) error {
		fields, err := cdx.CDXJProperties(c)
		if err != nil {
			return err
		}
		donor := fields.Filenames().Original
		for _, name := range []string{c.GetFilename(), donor} {
			lower := strings.ToLower(name)
			if !fs.ValidPath(name) || strings.Contains(name, "\\") || (!strings.HasSuffix(lower, ".warc") && !strings.HasSuffix(lower, ".warc.gz")) {
				continue
			}
			id := flatArchiveID(name)
			if _, exists := a.files[id]; exists {
				continue
			}
			// Remember failed probes as well, so a later row or lookup cannot
			// register an archive which was unavailable at startup.
			a.files[id] = nil
			local, err := filepath.Localize(name)
			if err != nil {
				continue
			}
			info, err := root.Stat(local)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			file, err := root.Open(local)
			if err != nil {
				continue
			}
			if err := file.Close(); err != nil {
				return err
			}
			a.files[id] = &registeredWARC{name: local, info: info}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := idx.Check(); err != nil {
		return nil, err
	}
	return a, nil
}

// resolveFilenames verifies each referenced file before exposing its generation-specific URL.
func (a *flatArchives) resolveFilenames(_ context.Context, _ *cdx.Capture, names *cdx.ArchiveFilenames) error {
	for _, field := range []*string{&names.Capture, &names.Original} {
		name := *field
		if name == "" || name == "-" {
			continue
		}
		id := flatArchiveID(name)
		registered := a.files[id]
		if registered == nil {
			return fmt.Errorf("invalid WARC filename %q", name)
		}
		st, err := a.root.Stat(registered.name)
		if err != nil {
			return fmt.Errorf("referenced WARC %q unavailable", name)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("expected regular WARC file")
		}
		generation := flatGeneration(st)
		if !registered.matches(st) {
			return fmt.Errorf("referenced WARC %q changed; restart with the matching index", name)
		}
		*field = archiveapi.VirtualFilename(id, generation, name)
	}
	return nil
}

func (w *registeredWARC) matches(st os.FileInfo) bool {
	return os.SameFile(w.info, st) && w.info.Size() == st.Size() && w.info.ModTime().Equal(st.ModTime())
}

func flatGeneration(st os.FileInfo) string {
	return fmt.Sprintf("%x-%x", st.Size(), st.ModTime().UnixNano())
}

func (a *flatArchives) serve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	registered := a.files[id]
	if registered == nil {
		http.NotFound(w, r)
		return
	}
	name := registered.name
	info, err := a.root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	f, err := a.root.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	gen := flatGeneration(st)
	if gen != r.PathValue("generation") || !registered.matches(st) {
		http.Error(w, "archive changed; restart with the matching index", http.StatusGone)
		return
	}
	if strings.TrimPrefix(r.URL.Path, "/archives/") != archiveapi.VirtualFilename(id, gen, name) {
		http.NotFound(w, r)
		return
	}
	archiveapi.ServeWARC(w, r, name, id, gen, st.ModTime(), f)
}
