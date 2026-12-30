// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx/keyvalue"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
)

type replayIndex struct {
	cdx.API
	results []cdx.CdxResponse
}

func (i replayIndex) Search(ctx context.Context, _ cdx.Request, out chan<- cdx.CdxResponse) error {
	go func() {
		defer close(out)
		for _, result := range i.results {
			select {
			case out <- result:
			case <-ctx.Done():
				return
			}
		}
	}()
	return nil
}

type replayLoader struct {
	loader.API
	refs []string
}

func (l *replayLoader) RecordByStorageRef(_ context.Context, ref string) (gowarc.WarcRecord, error) {
	l.refs = append(l.refs, ref)
	return nil, cdxstore.ErrArchiveChanged
}

func TestResourceSearchResults(t *testing.T) {
	failure := keyvalue.CdxResponse{Error: errors.New("index read failed")}
	valid := keyvalue.CdxResponse{Value: &cdx.Capture{Ref: "selected"}}
	for _, tt := range []struct {
		name    string
		results []cdx.CdxResponse
		status  int
		refs    []string
	}{
		{"empty", nil, http.StatusNotFound, nil},
		{"single error", []cdx.CdxResponse{failure}, http.StatusInternalServerError, nil},
		{"multiple errors", []cdx.CdxResponse{failure, failure}, http.StatusInternalServerError, nil},
		{"valid after error", []cdx.CdxResponse{failure, valid}, http.StatusConflict, []string{"selected"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			records := &replayLoader{}
			h := Handler{Index: replayIndex{results: tt.results}, Loader: records}
			router := httprouter.New()
			router.HandlerFunc(http.MethodGet, "/web/:timestamp/*url", h.resource)
			req := httptest.NewRequest(http.MethodGet, "/web/20210101000000id_/http://example.org/", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tt.status || !slices.Equal(records.refs, tt.refs) {
				t.Fatalf("status %d, loaded %q, want status %d, loaded %q", w.Code, records.refs, tt.status, tt.refs)
			}
			if tt.status == http.StatusInternalServerError && w.Body.String() != failure.Error.Error()+"\n" {
				t.Errorf("unexpected search error body %q", w.Body.String())
			}
		})
	}
}
