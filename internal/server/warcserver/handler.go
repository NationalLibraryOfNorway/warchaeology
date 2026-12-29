// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warcserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/loader"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/server/api"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/server/handlers"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
	"github.com/nationallibraryofnorway/whatwg-url/url"
)

type Config struct {
	PrefixSearchLimit int
	IsWarcServer      bool
}

type Handler struct {
	Index  cdx.API
	Loader loader.API
	Config *Config
}

func (h Handler) Routes() []api.Route {
	return []api.Route{
		{Method: http.MethodGet, Path: "/cdx", Handler: h.index},
		{Method: http.MethodGet, Path: "/web/:timestamp/*url", Handler: h.resource},
	}
}

func (h Handler) index(w http.ResponseWriter, r *http.Request) {
	coreAPI, err := parseValues(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// limit the number of results when prefix searching
	if coreAPI.MatchType() == cdx.MatchTypePrefix &&
		coreAPI.Limit() == 0 {
		coreAPI.SetLimit(h.Config.PrefixSearchLimit)
	}

	if coreAPI.Sort() == cdx.SortClosest &&
		coreAPI.MatchType() == cdx.MatchTypeExact {
		coreAPI.SetMatchType(cdx.MatchTypeVerbatim)
	}

	start := time.Now()
	count := 0
	var bytes int64
	defer func() {
		slog.Debug("Warcserver", "count", count, "bytes", bytes, "duration", time.Since(start))
	}()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	response := make(chan cdx.CdxResponse)

	if err = h.Index.Search(ctx, coreAPI, response); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Search failed", "request", coreAPI, "error", err)
		return
	}

	for res := range response {
		err := res.GetError()
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			slog.Warn("failed result", "error", err)
			continue
		}
		capture := res.GetCdx()
		pywb := &cdx.Pywb{Cdx: capture}

		var b []byte

		switch coreAPI.Output() {
		case api.OutputJson:
			b, err = pywb.MarshalJSON()
		default:
			b, err = pywb.MarshalCdxj()
		}

		if err != nil {
			slog.Warn("failed to marshal result", "error", err)
			return
		}
		n, err := w.Write(b)
		if err != nil {
			slog.Warn("failed to write result", "error", err)
			return
		}
		bytes += int64(n)
		count++
	}
}

func (h Handler) resource(w http.ResponseWriter, r *http.Request) {
	uri, closest := parseResourceRequest(r)

	closestAPI, err := parseClosest(uri, closest)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	slog := slog.With("closest", closest, "url", uri)

	start := time.Now()
	defer func() {
		slog.Debug("Fetched resource", "duration", time.Since(start))
	}()

	ctx, cancelQuery := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancelQuery()

	// query API
	response := make(chan cdx.CdxResponse)
	err = h.Index.Search(ctx, closestAPI, response)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to search closest", "error", err)
		return
	}

	var res cdx.CdxResponse
	for res = range response {
		err := res.GetError()
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			slog.Warn("Failed cdx response", "error", res.GetError())
			continue
		}
		if res.GetCdx() == nil {
			http.NotFound(w, r)
			return
		}
		break
	}
	if res == nil {
		http.NotFound(w, r)
		return

	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	capture := res.GetCdx()
	warcRecord, err := h.Loader.RecordByStorageRef(loader.WithCapture(ctx, capture), capture.GetRef())
	if err != nil {
		status := http.StatusInternalServerError
		if _, ok := errors.AsType[loader.WarcRefersToNotFoundError](err); ok {
			status = http.StatusNotFound
		} else if errors.Is(err, cdxstore.ErrArchiveChanged) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		slog.Error("Failed to load record", "error", err)
		return
	}
	defer func() {
		if err := warcRecord.Close(); err != nil {
			slog.Warn("Failed to close replay source", "error", err)
		}
	}()

	block, ok := warcRecord.Block().(gowarc.HttpResponseBlock)
	if !ok {
		err := fmt.Errorf("record not renderable: %s", warcRecord)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to load resource", "error", err)
		return
	}

	headers := block.HttpHeader()
	if headers == nil {
		http.Error(w, "invalid archived HTTP response headers", http.StatusInternalServerError)
		return
	}

	s := block.HttpStatusCode()

	if !isRedirect(s) {
		raw, err := block.RawBytes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			slog.Error("Failed to load resource", "error", err)
			return
		}
		err = handlers.RenderHTTP(w, raw)
		if err != nil {
			slog.Warn("Failed to load resource", "error", err)
		}
		return
	}
	// handle redirect
	location := headers.Get("Location")
	if location == "" {
		err := errors.New("empty redirect location")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to load resource", "error", err)
		return
	}

	destination := location
	locUrl, err := url.Parse(location)
	if errors.Is(err, url.ErrMissingSchemeNonRelativeURL) {
		locUrl, err = closestAPI.Url().Parse(location)
		if err != nil {
			err = fmt.Errorf("failed to parse relative location header as URL: %s: %s: %w", warcRecord, location, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			slog.Error("Failed to load resource", "error", err)
			return
		}
		destination = locUrl.String()
	}
	if err != nil {
		err = fmt.Errorf("failed to parse location header as URL: %s: %s: %w", warcRecord, location, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to load resource", "error", err)
		return
	}

	response = make(chan cdx.CdxResponse)
	err = h.Index.Search(ctx, api.ClosestRequest(closest, destination, locUrl), response)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to find closest redirect", "error", err)
		return
	}

	// fields needed to rewrite the location header
	var sts string
	var loc string

	for res := range response {
		if res.GetError() != nil {
			slog.Warn("Failed cdx response", "error", res.GetError())
			continue
		}
		capture := res.GetCdx()
		sts = timestamp.Format14(capture.GetSts().AsTime())
		loc = capture.GetUri()
		break
	}
	if loc == "" {
		http.NotFound(w, r)
		return
	}
	before, after, ok := strings.Cut(loc, "?")
	params := httprouter.ParamsFromContext(r.Context())
	prefix := strings.TrimSuffix(r.URL.Path, params.ByName("timestamp")+params.ByName("url"))
	path := prefix + sts + "id_/" + before
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	u, err := url.Parse(scheme + "://" + host)
	if err != nil {
		err := fmt.Errorf("failed to construct redirect location: %s: %w", loc, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		slog.Error("Failed to load resource", "error", err)
		return
	}
	u.SetPathname(path)
	if ok {
		u.SetSearch(after)
	}
	handlers.RenderRedirect(w, u.String())
}

func isRedirect(code int) bool {
	return code == http.StatusMovedPermanently ||
		code == http.StatusFound || code == http.StatusSeeOther ||
		code == http.StatusTemporaryRedirect ||
		code == http.StatusPermanentRedirect
}
