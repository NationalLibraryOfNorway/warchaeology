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
		var err error
		defer cancel()
		defer r.DeleteTask(r.Id)

		report.Status = schema.Report_RUNNING
		reportData := &schema.ReportData{
			CountByStatusCode:  make(map[string]uint64),
			CountByRecordType:  make(map[string]uint64),
			CountByContentType: make(map[string]uint64),
			CountByScheme:      make(map[string]uint64),
		}
		report.Data = reportData

		defer func() {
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
			err = r.SaveReport(ctx, report)
			if err != nil {
				slog.Error("Failed to save report", "error", err)
			}
		}()

		results := make(chan cdx.CdxResponse)
		err = r.Search(ctx, req, results)
		if err != nil {
			return
		}

		var (
			resp                       CdxResponse
			key                        CdxKey
			capture                    *schema.Cdx
			surtDomain, prevSurtDomain string
			ts, prevTs                 time.Time
			path, prevPath             string
			contentType                string
			ok                         bool
		)

		// Group by normalized URL and timestamp. Ports and query ordering can
		// interleave captures of the same URL, so sort the selected results.
		orderedKeys := cdx.NewSorter("", false)
		defer func() { err = errors.Join(err, orderedKeys.Close()) }()
		targets := make(map[string]struct{})
		countKey := func(key CdxKey) {
			// Update surtDomain
			prevSurtDomain = surtDomain
			surtDomain = key.Domain()

			if surtDomain != prevSurtDomain {
				// Increment number of domains
				reportData.NrOfDomains++

				// Update target
				domain := deSurtDomain(surtDomain)
				target, domainErr := publicsuffix.EffectiveTLDPlusOne(domain)
				if domainErr != nil {
					slog.Warn("failed to get effective tld plus one", "domain", domain)
					target = domain
				}
				targets[target] = struct{}{}
			}

			prevPath = path
			path = key.Path()

			prevTs = ts
			ts = key.Time()

			// Count immediate redirects on the same host as one homepage capture.
			if path == "/" && (prevPath != path || surtDomain != prevSurtDomain || ts.Sub(prevTs).Abs() > 5*time.Second) {
				reportData.NrOfTargetCaptures++
			}

			// Different path or domain means new url
			// (deliberately ignoring scheme, port and userinfo).
			if path != prevPath || surtDomain != prevSurtDomain {
				reportData.NrOfUrls++
			}
		}
		updateCount := 0
		tick := time.NewTicker(r.UpdateInterval)
		defer tick.Stop()
		for result := range results {
			tock := false
			select {
			case <-ctx.Done():
				err = ctx.Err()
				return
			case <-tick.C:
				tock = true
			default:
			}
			resp, ok = result.(CdxResponse)
			if !ok {
				panic("assert: result (index.CdxResponse) is not a keyvalue.CdxResponse")
			}
			key = resp.Key
			capture = resp.Value

			report.Progress = string(key)

			if tock || updateCount%r.UpdateThreshold == 0 {
				report.Duration = durationpb.New(time.Since(report.GetStartTime().AsTime()))
				updateCount = 0

				err = r.SaveReport(ctx, report)
				if err != nil {
					return
				}
			}

			reportData.NrOfRecords++
			updateCount++

			err = result.GetError()
			if err != nil {
				return
			}

			if err = orderedKeys.Add(ctx, reportKey(key)); err != nil {
				return
			}

			// Group content type by mime type
			contentType = strings.SplitN(capture.GetMct(), ";", 2)[0]

			reportData.CountByStatusCode[strconv.Itoa(int(capture.GetHsc()))]++
			reportData.CountByRecordType[capture.GetSrt()]++
			reportData.CountByContentType[contentType]++
			scheme, _, _ := strings.Cut(capture.GetUri(), ":")
			reportData.CountByScheme[scheme]++
			reportData.ContentLength += uint64(capture.GetCle())
			reportData.PayloadLength += uint64(capture.GetPle())
			if length := capture.GetRle(); length >= 0 {
				reportData.RecordLength += uint64(length)
			}
		}
		err = orderedKeys.ForEach(ctx, func(k string) error {
			countKey(CdxKey(k))
			return nil
		})
		reportData.NrOfTargets = uint64(len(targets))
	}()

	return initial, nil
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
