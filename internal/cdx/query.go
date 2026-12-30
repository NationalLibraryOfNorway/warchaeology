// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdx

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
	"google.golang.org/protobuf/proto"
)

// QuerySource supplies ordered captures without requiring writable metadata APIs.
const (
	collapseLast  = "last"
	matchExact    = "exact"
	matchDomain   = "domain"
	paramPageSize = "pageSize"
	outputJSON    = "json"
)

type QuerySource interface {
	Scan(context.Context, string, string, func(*Capture) error) error
}
type BlockSource interface {
	ScanPage(context.Context, string, string, int, int, func(*Capture) error) (int, error)
}
type QueryState struct {
	Scanned   int  `json:"scanned"`
	Returned  int  `json:"returned"`
	Truncated bool `json:"truncated"`
}

// consoleStatus is the final NDJSON item emitted after a console query.
type consoleStatus struct {
	QueryState
	OverflowSkipped bool   `json:"overflowSkipped,omitzero"`
	Error           string `json:"error,omitempty"`
}

type OrderedQuerySource interface {
	ScanOrdered(context.Context, Query, func(*Capture) error) error
}
type Query struct {
	scanInline                                                 func(context.Context, string, string, func(*Capture) error) error
	preferredExactKey                                          string
	ScanLimit                                                  int
	State                                                      *QueryState
	Collapse, CollapseTo                                       string
	Predicate                                                  func(*Capture) bool
	Lower, Upper, Key, Match, From, To, Order, Closest, Output string
	Limit, Page, PageSize                                      int
	Paginate, ShowPages                                        bool
	Fields                                                     []string
	Filters                                                    []captureFilter
}
type captureFilter struct {
	field, value  string
	negate, exact bool
	regex         *regexp.Regexp
}

// Validate the complete query before any output is written.
func ParseQuery(v url.Values) (Query, error) {
	q := Query{
		Match:    v.Get("matchType"),
		From:     v.Get("from"),
		To:       v.Get("to"),
		Order:    v.Get("sort"),
		Closest:  v.Get("closest"),
		Output:   v.Get("output"),
		Limit:    0,
		PageSize: 10,
	}
	raw := v.Get("url")
	if raw == "" && v.Get("urlkey") == "" {
		return q, fmt.Errorf("url is required")
	}
	if strings.HasPrefix(raw, "*.") {
		raw = raw[2:]
		q.Match = matchDomain
	}
	if before, ok := strings.CutSuffix(raw, "*"); ok {
		raw = before
		q.Match = "prefix"
	}
	q.Key = v.Get("urlkey")
	if q.Key == "" {
		if v.Get("method") != "" || v.Get("requestBody") != "" {
			var err error
			q.Key, err = CaptureURLKey(raw, v.Get("method"), v.Get("requestBody"))
			if err != nil {
				return q, err
			}
		} else {
			q.Key = CanonicalKey(raw)
		}
	}
	q.Collapse = v.Get("collapse")
	q.CollapseTo = v.Get("collapseTo")
	if q.CollapseTo != "" && q.CollapseTo != "first" && q.CollapseTo != collapseLast {
		return q, fmt.Errorf("invalid collapseTo")
	}
	if q.Collapse != "" {
		_, width, has := strings.Cut(q.Collapse, ":")
		if has {
			n, e := strconv.Atoi(width)
			if e != nil || n < 1 {
				return q, fmt.Errorf("invalid collapse width")
			}
		}
	}
	if q.Match == "" {
		q.Match = matchExact
	}
	q.Lower = q.Key
	switch q.Match {
	case matchExact:
		q.Lower += " "
	case "prefix":
	case "host":
		q.Lower = strings.SplitN(q.Key, ")", 2)[0] + ")"
	case matchDomain:
		q.Lower = strings.SplitN(q.Key, ")", 2)[0]
	default:
		return q, fmt.Errorf("invalid matchType")
	}
	q.Upper = prefixEnd(q.Lower)
	for _, p := range []struct {
		k   string
		dst *int
	}{{"limit", &q.Limit}, {"page", &q.Page}, {paramPageSize, &q.PageSize}} {
		if v.Has(p.k) {
			n, e := strconv.Atoi(v.Get(p.k))
			if e != nil || n < 0 || (p.k == paramPageSize && n == 0) {
				return q, fmt.Errorf("invalid %s", p.k)
			}
			*p.dst = n
		}
	}
	q.Paginate = v.Has("page") || v.Has(paramPageSize) || v.Has("showNumPages")
	if q.Match == matchExact && !q.Paginate && !v.Has("urlkey") && !v.Has("method") && !v.Has("requestBody") {
		q.PreferArchivedSpelling(raw)
	}
	q.ShowPages = v.Get("showNumPages") == "true"
	if q.Order != "" && q.Order != "reverse" && q.Order != "closest" {
		return q, fmt.Errorf("invalid sort")
	}
	if q.Order == "closest" && q.Closest == "" {
		return q, fmt.Errorf("closest timestamp required")
	}
	if q.Closest != "" {
		if _, err := timestamp.ParsePartial(q.Closest); err != nil {
			return q, err
		}
	}
	for _, s := range []string{q.From, q.To} {
		if len(s) > 14 {
			return q, fmt.Errorf("invalid timestamp")
		}
		for _, r := range s {
			if r < '0' || r > '9' {
				return q, fmt.Errorf("invalid timestamp")
			}
		}
	}
	if q.Output != "" && q.Output != "cdxj" && q.Output != outputJSON && !IsLegacy(q.Output) {
		return q, fmt.Errorf("invalid output")
	}
	f := v.Get("fields")
	if f == "" {
		f = v.Get("fl")
	}
	if f != "" {
		if IsLegacy(q.Output) {
			return q, fmt.Errorf("field projection is incompatible with %s", q.Output)
		}
		q.Fields = strings.Split(f, ",")
		for i, f := range q.Fields {
			q.Fields[i] = fieldAlias(f)
		}
	}
	for _, f := range v["filter"] {
		c := captureFilter{}
		if strings.HasPrefix(f, "!") {
			c.negate = true
			f = f[1:]
		}
		mode := byte(0)
		if strings.HasPrefix(f, "=") || strings.HasPrefix(f, "~") {
			mode = f[0]
			f = f[1:]
		}
		var ok bool
		c.field, c.value, ok = strings.Cut(f, ":")
		if !ok {
			return q, fmt.Errorf("invalid filter")
		}
		c.exact = mode == '='
		if mode == '~' {
			var e error
			c.regex, e = regexp.Compile("^(?:" + c.value + ")")
			if e != nil {
				return q, e
			}
		}
		q.Filters = append(q.Filters, c)
	}
	return q, nil
}

// PreferArchivedSpelling enables exact lookup using the embedded CDX spelling.
func (q *Query) PreferArchivedSpelling(raw string) {
	q.preferredExactKey = TrailingSlashKey(raw, q.Key)
}

// TrailingSlashKey returns the alternate lookup key for a path ending in a slash.
func TrailingSlashKey(raw, native string) string {
	target, _, _ := strings.Cut(raw, "#")
	if !strings.HasSuffix(target, "/") || strings.HasSuffix(native, "/") || strings.Contains(native, "?") {
		return ""
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.ForceQuery || u.EscapedPath() == "/" {
		return ""
	}
	return native + "/"
}

func prefixEnd(s string) string {
	b := []byte(s)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 255 {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

func (q Query) Accept(c *Capture) bool {
	if q.Predicate != nil && !q.Predicate(c) {
		return false
	}
	if q.Match == matchDomain {
		host, _, _ := strings.Cut(q.Key, ")")
		ch, _, _ := strings.Cut(c.GetSsu(), ")")
		if ch != host && !strings.HasPrefix(ch, host+",") {
			return false
		}
	}
	ts := timestamp.Format14(c.GetSts().AsTime())
	if q.From != "" && ts < q.From+strings.Repeat("0", 14-len(q.From)) {
		return false
	}
	if q.To != "" && ts > q.To+strings.Repeat("9", 14-len(q.To)) {
		return false
	}
	if len(q.Filters) == 0 {
		return true
	}
	m, e := CDXJProperties(c)
	if e != nil {
		return false
	}
	m["urlkey"] = c.GetSsu()
	m["timestamp"] = ts
	for _, f := range q.Filters {
		s := fmt.Sprint(m[f.field])
		ok := strings.Contains(s, f.value)
		if f.exact {
			ok = s == f.value
		}
		if f.regex != nil {
			ok = f.regex.MatchString(s)
		}
		if ok == f.negate {
			return false
		}
	}
	return true
}

var errLimit = errors.New("query limit reached")

// Ordered sources, pagination and external-sort fallbacks share filter and collapse semantics.
func (q Query) Run(ctx context.Context, src QuerySource, emit func(*Capture) error) (_ int, resultErr error) {
	var target time.Time
	if q.Order == "closest" {
		var err error
		target, err = timestamp.ParsePartial(q.Closest)
		if err != nil {
			return 0, err
		}
	}
	if q.State == nil {
		q.State = &QueryState{}
	}
	output := queryOutput{query: q, emit: emit}
	ordered, _ := src.(OrderedQuerySource)
	if q.Match != matchExact || q.Order == "" || q.Paginate {
		ordered = nil
	}
	var sorter *Sorter
	if q.Order != "" && ordered == nil {
		sorter = NewSorter("", false)
		defer func() { resultErr = errors.Join(resultErr, sorter.Close()) }()
	}
	seq := uint64(0)
	availability, checkAvailability := src.(interface {
		Available(context.Context, *Capture) (bool, error)
	})
	visit := func(c *Capture) error {
		if q.ScanLimit > 0 && q.State.Scanned >= q.ScanLimit {
			q.State.Truncated = true
			return errLimit
		}
		q.State.Scanned++
		if !q.Accept(c) {
			return nil
		}
		if checkAvailability {
			ok, err := availability.Available(ctx, c)
			if err != nil || !ok {
				return err
			}
		}
		if sorter == nil {
			return output.send(c)
		}
		seq++
		return q.addSortRecord(ctx, sorter, c, target, seq)
	}
	pages, err := q.scanCandidates(ctx, src, ordered, visit)
	if errors.Is(err, errLimit) {
		err = nil
	}
	if err != nil || q.ShowPages {
		return pages, err
	}
	if sorter != nil {
		err = emitSorted(ctx, sorter, output.send)
	}
	if err == nil && output.pending != nil {
		if e := output.sendLimited(output.pending); e != nil && !errors.Is(e, errLimit) {
			err = e
		}
	}
	return pages, err
}

type queryOutput struct {
	query   Query
	emit    func(*Capture) error
	count   int
	pending *Capture
	lastKey string
	hasLast bool
}

func (out *queryOutput) sendLimited(c *Capture) error {
	q := out.query
	if q.Limit > 0 && out.count >= q.Limit {
		q.State.Truncated = true
		return errLimit
	}
	if e := out.emit(c); e != nil {
		return e
	}
	out.count++
	q.State.Returned = out.count
	return nil
}

func (q Query) collapseKey(c *Capture) (string, error) {
	field, width, _ := strings.Cut(q.Collapse, ":")
	m, err := CDXJProperties(c)
	if err != nil {
		return "", err
	}
	m["timestamp"] = timestamp.Format14(c.GetSts().AsTime())
	m["urlkey"] = c.GetSsu()
	value := fmt.Sprint(m[fieldAlias(field)])
	n, _ := strconv.Atoi(width)
	if n > 0 && len(value) > n {
		value = value[:n]
	}
	return value, nil
}

func (out *queryOutput) send(c *Capture) error {
	if out.query.Collapse == "" {
		return out.sendLimited(c)
	}
	key, err := out.query.collapseKey(c)
	if err != nil {
		return err
	}
	keepLast := out.query.CollapseTo == collapseLast
	if out.hasLast && key == out.lastKey {
		if keepLast {
			out.pending = c
		}
		return nil
	}
	if keepLast {
		if out.pending != nil {
			if err := out.sendLimited(out.pending); err != nil {
				return err
			}
		}
		out.pending = c
	} else if err := out.sendLimited(c); err != nil {
		return err
	}
	out.lastKey, out.hasLast = key, true
	return nil
}

func (q Query) scanCandidates(ctx context.Context, src QuerySource, ordered OrderedQuerySource, visit func(*Capture) error) (int, error) {
	if q.Paginate {
		b, ok := src.(BlockSource)
		if !ok {
			return 0, fmt.Errorf("block pagination requires zipnum")
		}
		if q.ShowPages {
			visit = nil
		}
		return b.ScanPage(ctx, q.Lower, q.Upper, q.Page, q.PageSize, visit)
	}
	scan := func(candidate Query) error {
		if ordered != nil {
			return ordered.ScanOrdered(ctx, candidate, visit)
		}
		if candidate.scanInline != nil {
			return candidate.scanInline(ctx, candidate.Lower, candidate.Upper, visit)
		}
		return src.Scan(ctx, candidate.Lower, candidate.Upper, visit)
	}
	if q.preferredExactKey == "" {
		return 0, scan(q)
	}
	preferred := q
	preferred.Key = q.preferredExactKey
	preferred.Lower = preferred.Key + " "
	preferred.Upper = prefixEnd(preferred.Lower)
	before := q.State.Scanned
	err := scan(preferred)
	// Any visible candidate establishes the spelling, even if filtered out.
	if err != nil || q.State.Scanned != before || q.State.Truncated {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, scan(q)
}

func (q Query) addSortRecord(ctx context.Context, sorter *Sorter, c *Capture, target time.Time, seq uint64) error {
	raw, e := proto.Marshal(c)
	if e != nil {
		return e
	}
	b := base64.StdEncoding.EncodeToString(raw)
	key := c.GetSsu() + " " + timestamp.FormatNano(c.GetSts().AsTime())
	if q.Order == "reverse" {
		var sb strings.Builder
		for _, x := range []byte(key) {
			fmt.Fprintf(&sb, "%02x", 255-x)
		}
		key = sb.String() + "ff"
	} else {
		seconds, nanos := timestamp.Distance(c.GetSts().AsTime(), target)
		key = fmt.Sprintf("%020d.%09d", seconds, nanos)
	}
	return sorter.Add(ctx, fmt.Sprintf("%s\t%020d\t%s", key, seq, b))
}

func emitSorted(ctx context.Context, sorter *Sorter, send func(*Capture) error) error {
	var err error
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		e := sorter.WriteTo(ctx, w)
		_ = w.CloseWithError(e)
		done <- e
	}()
	br := bufio.NewReader(r)
	for {
		line, e := readSortLine(br)
		if e == io.EOF {
			break
		}
		if e != nil {
			err = e
			break
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			err = fmt.Errorf("invalid sort record")
			break
		}
		raw, e := base64.StdEncoding.DecodeString(parts[2])
		c := &Capture{}
		if e == nil {
			e = proto.Unmarshal(raw, c)
		}
		if e != nil {
			err = e
			break
		}
		if e = send(c); e != nil {
			if !errors.Is(e, errLimit) {
				err = e
			}
			break
		}
	}
	_ = r.Close()
	sortErr := <-done
	if err == nil && sortErr != nil && !errors.Is(sortErr, io.ErrClosedPipe) {
		err = sortErr
	}
	return err
}

func CDXHandler(src QuerySource) http.HandlerFunc { return CDXHandlerWithLimits(src, 10000, 10000) }
func CDXHandlerWithLimits(src QuerySource, scanLimit, resultLimit int) http.HandlerFunc {
	return HTTPQueryOptions{ScanLimit: scanLimit, ResultLimit: resultLimit}.Handler(src)
}

type HTTPQueryOptions struct {
	ScanLimit, ResultLimit int
	Console                bool
	ScanInline             func(context.Context, string, string, func(*Capture) error) error
	// ResolveFilenames rewrites archive locations for replay output.
	ResolveFilenames func(context.Context, *Capture, *ArchiveFilenames) error
}

func (o HTTPQueryOptions) Handler(src QuerySource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, e := ParseQuery(r.URL.Query())
		if e != nil {
			http.Error(w, e.Error(), http.StatusBadRequest)
			return
		}
		if o.Console {
			q.Output = outputJSON
			if q.ShowPages {
				http.Error(w, "page counts unavailable in console", http.StatusBadRequest)
				return
			}
		}
		q.ScanLimit = o.ScanLimit
		if q.Limit == 0 || q.Limit > o.ResultLimit {
			q.Limit = o.ResultLimit
		}
		q.State = &QueryState{}
		if o.ScanInline != nil && q.Match != matchExact && !q.Paginate {
			q.scanInline = o.ScanInline
			w.Header().Set("X-CDX-Overflow-Skipped", "true")
		}
		if !o.Console {
			w.Header().Set("Trailer", "X-Cdx-Truncated, X-Cdx-Scanned, X-Cdx-Returned, X-Cdx-Error")
			defer func() {
				w.Header().Set("X-Cdx-Truncated", strconv.FormatBool(q.State.Truncated))
				w.Header().Set("X-Cdx-Scanned", strconv.Itoa(q.State.Scanned))
				w.Header().Set("X-Cdx-Returned", strconv.Itoa(q.State.Returned))
			}()
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if q.Output == outputJSON || q.ShowPages {
			w.Header().Set("Content-Type", "application/x-ndjson")
		}
		wrote := false
		ctx := r.Context()
		pages, e := q.Run(ctx, src, func(c *Capture) error {
			fields, err := CDXJProperties(c)
			if err != nil {
				return err
			}
			if err := o.resolveFilenames(ctx, c, fields); err != nil {
				return err
			}
			line, err := q.captureLine(c, fields)
			if err != nil {
				return err
			}
			wrote = true
			_, err = w.Write(append(line, '\n'))
			return err
		})
		if o.Console {
			status := consoleStatus{QueryState: *q.State, OverflowSkipped: q.scanInline != nil}
			if e != nil {
				status.Error = e.Error()
			}
			_ = json.MarshalEncode(jsontext.NewEncoder(w), []consoleStatus{status})
			return
		}
		if e != nil {
			w.Header().Set("X-Cdx-Error", e.Error())
			if !wrote {
				http.Error(w, e.Error(), http.StatusInternalServerError)
			}
			return
		}
		if q.ShowPages {
			_ = json.MarshalEncode(jsontext.NewEncoder(w), map[string]int{"pages": pages, paramPageSize: q.PageSize})
		}
	}
}

func (o HTTPQueryOptions) resolveFilenames(ctx context.Context, c *Capture, m CDXJFields) error {
	if o.ResolveFilenames == nil {
		return nil
	}
	before := m.Filenames()
	after := before
	if err := o.ResolveFilenames(ctx, c, &after); err != nil {
		return err
	}
	// Preserve absent, placeholder and extension values unless the backend rewrites them.
	if before.Capture != after.Capture {
		m["filename"] = after.Capture
	}
	if before.Original != after.Original {
		m["orig.filename"] = after.Original
	}
	return nil
}

func (q Query) captureLine(c *Capture, m CDXJFields) ([]byte, error) {
	if IsLegacy(q.Output) {
		return LegacyLine(c, m, q.Output)
	}
	ts := timestamp.Format14(c.GetSts().AsTime())
	if q.Output == outputJSON {
		m["urlkey"] = c.GetSsu()
		m["timestamp"] = ts
	}
	if len(q.Fields) > 0 {
		selected := CDXJFields{}
		for _, f := range q.Fields {
			if v, ok := m[f]; ok {
				selected[f] = v
			}
		}
		m = selected
	}
	b, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	if q.Output != outputJSON {
		b = append([]byte(c.GetSsu()+" "+ts+" "), b...)
	}
	return b, nil
}

func fieldAlias(field string) string {
	switch field {
	case "original":
		return "url"
	case "mimetype":
		return "mime"
	case "statuscode":
		return "status"
	}
	return field
}
