// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package keyvalue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx/schema"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/server/api"
	"golang.org/x/net/publicsuffix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type ReportGenerator struct {
	cdx.ReportGenerator

	Id              string
	UpdateInterval  time.Duration
	UpdateThreshold int
}

func NewReportGenerator(g cdx.ReportGenerator) (*ReportGenerator, error) {
	id := uuid.NewV7()
	return &ReportGenerator{
		Id:              id.String(),
		UpdateInterval:  5 * time.Second,
		UpdateThreshold: 100000,
		ReportGenerator: g,
	}, nil
}

func mapRequestToStructPb(req cdx.Request) (*structpb.Struct, error) {
	searchReq, ok := req.(*api.SearchRequest)
	if !ok {
		panic("assert: req (index.Request) is not a *api.SearchRequest")
	}
	values := searchReq.Values
	m := make(map[string]any, len(values))
	for k, v := range values {
		if len(v) == 1 {
			m[k] = v[0]
		} else {
			m[k] = strings.Join(v, ",")
		}
	}
	return structpb.NewStruct(m)
}

func (r ReportGenerator) Generate(ctx context.Context, req cdx.Request) (*schema.Report, error) {
	if r.Id == "" {
		return nil, fmt.Errorf("report generator id is empty")
	}

	query, err := mapRequestToStructPb(req)
	if err != nil {
		return nil, err
	}

	report := &schema.Report{
		Id:        r.Id,
		StartTime: timestamppb.New(time.Now()),
		Status:    schema.Report_PENDING,
		Query:     query,
	}
	err = r.SaveReport(ctx, report)
	if err != nil {
		return nil, err
	}

	initial := proto.Clone(report).(*schema.Report)
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.AddTask(r.Id, cancel)
	go func() {
		defer cancel()
		defer r.DeleteTask(r.Id)
		r.runReport(ctx, req, report)
	}()
	return initial, nil
}

func (r ReportGenerator) runReport(ctx context.Context, req cdx.Request, report *schema.Report) {
	report.Status = schema.Report_RUNNING
	report.Data = &schema.ReportData{
		CountByStatusCode:  make(map[string]uint64),
		CountByRecordType:  make(map[string]uint64),
		CountByContentType: make(map[string]uint64),
		CountByScheme:      make(map[string]uint64),
	}
	var err error
	defer func() { r.finishReport(ctx, report, err) }()

	results := make(chan cdx.CdxResponse)
	err = r.Search(ctx, req, results)
	if err != nil {
		return
	}

	// Group by normalized URL and timestamp. Ports and query ordering can
	// interleave captures of the same URL, so sort the selected results.
	orderedKeys := cdx.NewSorter("", false)
	defer func() { err = errors.Join(err, orderedKeys.Close()) }()
	tick := time.NewTicker(r.UpdateInterval)
	defer tick.Stop()
	if err = r.collectResults(ctx, results, report, orderedKeys, tick.C); err != nil {
		return
	}
	err = countReportURLs(ctx, orderedKeys, report.Data)
}

func (r ReportGenerator) finishReport(ctx context.Context, report *schema.Report, err error) {
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		report.Error = err.Error()
		report.Status = schema.Report_FAILED
	} else {
		report.Progress = ""
		report.Status = schema.Report_COMPLETED
	}
	report.EndTime = timestamppb.New(time.Now())
	report.Duration = durationpb.New(report.GetEndTime().AsTime().Sub(report.GetStartTime().AsTime()))

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.SaveReport(ctx, report); err != nil {
		slog.Error("Failed to save report", "error", err)
	}
}

func (r ReportGenerator) collectResults(ctx context.Context, results <-chan cdx.CdxResponse, report *schema.Report, orderedKeys *cdx.Sorter, updates <-chan time.Time) error {
	updateCount := 0
	for result := range results {
		updateDue := false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-updates:
			updateDue = true
		default:
		}
		resp, ok := result.(CdxResponse)
		if !ok {
			panic("assert: result (index.CdxResponse) is not a keyvalue.CdxResponse")
		}
		report.Progress = string(resp.Key)

		if updateDue || updateCount%r.UpdateThreshold == 0 {
			report.Duration = durationpb.New(time.Since(report.GetStartTime().AsTime()))
			updateCount = 0

			if err := r.SaveReport(ctx, report); err != nil {
				return err
			}
		}
		report.Data.NrOfRecords++
		updateCount++
		if err := result.GetError(); err != nil {
			return err
		}
		if err := orderedKeys.Add(ctx, reportKey(resp.Key)); err != nil {
			return err
		}
		countCapture(report.Data, resp.Value)
	}
	return nil
}

func countCapture(data *schema.ReportData, capture *schema.Cdx) {
	contentType, _, _ := strings.Cut(capture.GetMct(), ";")
	data.CountByStatusCode[strconv.Itoa(int(capture.GetHsc()))]++
	data.CountByRecordType[capture.GetSrt()]++
	data.CountByContentType[contentType]++
	scheme, _, _ := strings.Cut(capture.GetUri(), ":")
	data.CountByScheme[scheme]++
	data.ContentLength += uint64(capture.GetCle())
	data.PayloadLength += uint64(capture.GetPle())
	if length := capture.GetRle(); length >= 0 {
		data.RecordLength += uint64(length)
	}
}

func countReportURLs(ctx context.Context, orderedKeys *cdx.Sorter, data *schema.ReportData) error {
	targets := make(map[string]struct{})
	var prevDomain, prevPath string
	var prevTime time.Time
	err := orderedKeys.ForEach(ctx, func(k string) error {
		key := CdxKey(k)
		domain := key.Domain()
		if domain != prevDomain {
			data.NrOfDomains++
			host := deSurtDomain(domain)
			target, domainErr := publicsuffix.EffectiveTLDPlusOne(host)
			if domainErr != nil {
				slog.Warn("failed to get effective tld plus one", "domain", host)
				target = host
			}
			targets[target] = struct{}{}
		}

		path, ts := key.Path(), key.Time()
		// Ignore scheme, port and userinfo when grouping URLs.
		newURL := path != prevPath || domain != prevDomain
		// Count immediate redirects on the same host as one homepage capture.
		if path == "/" && (newURL || ts.Sub(prevTime).Abs() > 5*time.Second) {
			data.NrOfTargetCaptures++
		}
		if newURL {
			data.NrOfUrls++
		}
		prevDomain, prevPath, prevTime = domain, path, ts
		return nil
	})
	data.NrOfTargets = uint64(len(targets))
	return err
}

// reportKey keeps the SURT path and timestamp and removes any explicit port.
func reportKey(key CdxKey) string {
	urlKey, tail, _ := strings.Cut(string(key), " ")
	stamp, _, _ := strings.Cut(tail, " ")
	authority, path, hasPath := strings.Cut(urlKey, ")")
	if hasPath {
		if _, port, err := net.SplitHostPort(authority); err == nil {
			if _, err := strconv.ParseUint(port, 10, 16); err == nil {
				urlKey = strings.TrimSuffix(authority, ":"+port) + ")" + path
			}
		}
	}
	return urlKey + " " + stamp
}
