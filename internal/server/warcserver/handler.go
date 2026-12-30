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

	logger := slog.With("closest", closest, "url", uri)

	start := time.Now()
	defer func() {
		logger.Debug("Fetched resource", "duration", time.Since(start))
	}()

	ctx, cancelQuery := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancelQuery()

	response := make(chan cdx.CdxResponse)
	err = h.Index.Search(ctx, closestAPI, response)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		logger.Error("Failed to search closest", "error", err)
		return
	}

	var firstErr error
	for res := range response {
		err := res.GetError()
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			logger.Warn("Failed cdx response", "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		capture := res.GetCdx()
		if capture == nil {
			break
		}
		replayCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		h.replayCapture(replayCtx, w, r, logger, capture, closestAPI)
		return
	}
	if firstErr != nil {
		http.Error(w, firstErr.Error(), http.StatusInternalServerError)
		return
	}
	http.NotFound(w, r)
}

func (h Handler) replayCapture(ctx context.Context, w http.ResponseWriter, r *http.Request, logger *slog.Logger, capture *cdx.Capture, closestAPI *api.SearchRequest) {
	warcRecord, err := h.Loader.RecordByStorageRef(loader.WithCapture(ctx, capture), capture.GetRef())
	if err != nil {
		status := http.StatusInternalServerError
		if _, ok := errors.AsType[loader.WarcRefersToNotFoundError](err); ok {
			status = http.StatusNotFound
		} else if errors.Is(err, cdxstore.ErrArchiveChanged) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		logger.Error("Failed to load record", "error", err)
		return
	}
	defer func() {
		if err := warcRecord.Close(); err != nil {
			logger.Warn("Failed to close replay source", "error", err)
		}
	}()

	block, ok := warcRecord.Block().(gowarc.HttpResponseBlock)
	if !ok {
		err := fmt.Errorf("record not renderable: %s", warcRecord)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		logger.Error("Failed to load resource", "error", err)
		return
	}

	headers := block.HttpHeader()
	if headers == nil {
		http.Error(w, "invalid archived HTTP response headers", http.StatusInternalServerError)
		return
	}

	if !isRedirect(block.HttpStatusCode()) {
		raw, err := block.RawBytes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			logger.Error("Failed to load resource", "error", err)
			return
		}
		err = handlers.RenderHTTP(w, raw)
		if err != nil {
			logger.Warn("Failed to load resource", "error", err)
		}
		return
	}

	request, err := redirectRequest(closestAPI, headers.Get("Location"), warcRecord)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		logger.Error("Failed to load resource", "error", err)
		return
	}
	h.replayRedirect(ctx, w, r, logger, request)
}

func redirectRequest(base *api.SearchRequest, location string, record gowarc.WarcRecord) (*api.SearchRequest, error) {
	if location == "" {
		return nil, errors.New("empty redirect location")
	}
	destination := location
	target, err := url.Parse(location)
	if errors.Is(err, url.ErrMissingSchemeNonRelativeURL) {
		target, err = base.Url().Parse(location)
		if err != nil {
			return nil, fmt.Errorf("failed to parse relative location header as URL: %s: %s: %w", record, location, err)
		}
		destination = target.String()
	} else if err != nil {
		return nil, fmt.Errorf("failed to parse location header as URL: %s: %s: %w", record, location, err)
	}
	return api.ClosestRequest(base.Closest(), destination, target), nil
}

func (h Handler) replayRedirect(ctx context.Context, w http.ResponseWriter, r *http.Request, logger *slog.Logger, request *api.SearchRequest) {
	response := make(chan cdx.CdxResponse)
	if err := h.Index.Search(ctx, request, response); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		logger.Error("Failed to find closest redirect", "error", err)
		return
	}

	var stamp, location string
	for res := range response {
		if res.GetError() != nil {
			logger.Warn("Failed cdx response", "error", res.GetError())
			continue
		}
		capture := res.GetCdx()
		stamp = timestamp.Format14(capture.GetSts().AsTime())
		location = capture.GetUri()
		break
	}
	if location == "" {
		http.NotFound(w, r)
		return
	}
	redirect, err := replayLocation(r, stamp, location)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		logger.Error("Failed to load resource", "error", err)
		return
	}
	handlers.RenderRedirect(w, redirect)
}

func replayLocation(r *http.Request, stamp, location string) (string, error) {
	before, after, ok := strings.Cut(location, "?")
	params := httprouter.ParamsFromContext(r.Context())
	prefix := strings.TrimSuffix(r.URL.Path, params.ByName("timestamp")+params.ByName("url"))
	path := prefix + stamp + "id_/" + before
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	u, err := url.Parse(scheme + "://" + host)
	if err != nil {
		return "", fmt.Errorf("failed to construct redirect location: %s: %w", location, err)
	}
	u.SetPathname(path)
	if ok {
		u.SetSearch(after)
	}
	return u.String(), nil
}

func isRedirect(code int) bool {
	return code == http.StatusMovedPermanently ||
		code == http.StatusFound || code == http.StatusSeeOther ||
		code == http.StatusTemporaryRedirect ||
		code == http.StatusPermanentRedirect
}
