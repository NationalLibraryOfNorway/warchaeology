// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"testing"
	"time"
)

func TestParseInterval(t *testing.T) {
	for spec, want := range map[string]interval{
		"year": {years: 1}, "month": {months: 1}, "day": {seconds: daySeconds},
		"P1Y": {years: 1}, "P3M": {months: 3}, "P1W": {seconds: 7 * daySeconds}, "P14D": {seconds: 14 * daySeconds},
		"P1Y6M": {years: 1, months: 6}, "PT1M": {seconds: 60}, "P1DT1H": {seconds: 90000},
		"P1Y2M3DT4H5M6S": {years: 1, months: 2, seconds: 273906},
		"P0Y0M0DT0H0M1S": {seconds: 1},
	} {
		if got, err := parseInterval(spec); err != nil || got != want {
			t.Errorf("parseInterval(%q) = %v, %v, want %v", spec, got, err, want)
		}
	}
	for _, spec := range []string{"", "3months", "2years", "14days", "week", "P0D", "P01M", "P-1Y", "-P1D", "P1.5M", "P", "PT", "P1DT", "PT0S", "P1W2D", "P1M1Y", "PT1M2H", "PT1.5S", "P1H", "P1D2D", "p1d", "P1m", "P2147483648W", "P99999999999999999999Y"} {
		if _, err := parseInterval(spec); err == nil {
			t.Errorf("accepted interval %q", spec)
		}
	}
}

func TestIntervalStart(t *testing.T) {
	anchor := time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC)
	before := time.Date(2024, 3, 31, 0, 30, 0, 0, time.FixedZone("UTC+1", 3600))
	want := time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC)
	if got := (interval{months: 1}).start(before, anchor); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestIntervalAliasFingerprint(t *testing.T) {
	for alias, iso := range map[string]string{"year": "P1Y", "month": "P1M", "day": "P1D"} {
		o := testOptions(t)
		fingerprint := func(spec string) string {
			t.Helper()
			o.Interval = spec
			if err := o.validateInterval(); err != nil {
				t.Fatal(err)
			}
			o.report.Configuration = o.configuration()
			if o.report.Configuration.Interval != alias || o.report.Configuration.Anchor != "" {
				t.Fatalf("unexpected settings for %s: %+v", spec, o.report.Configuration)
			}
			hash, err := o.fingerprint()
			if err != nil {
				t.Fatal(err)
			}
			return hash
		}
		if fingerprint(alias) != fingerprint(iso) {
			t.Errorf("%s and %s fingerprints differ", alias, iso)
		}
	}
}

func TestAnchoredPeriods(t *testing.T) {
	for _, tc := range []struct{ interval, anchor, date, want string }{
		{"P3M", "2020-02-01", "2020-01-31", "2019-11"},
		{"P3M", "2020-02-01", "2020-02-01", "2020-02"},
		{"P3M", "2020-02-01", "2020-04-30", "2020-02"},
		{"P3M", "2020-02-01", "2020-05-01", "2020-05"},
		{"P6M", "", "2024-12-31", "2024-07"},
		{"month", "2024-01-31", "2024-02-28", "2024-01-31"},
		{"month", "2024-01-31", "2024-02-29", "2024-02-29"},
		{"month", "2024-01-31", "2024-03-30", "2024-02-29"},
		{"month", "2024-01-31", "2024-03-31", "2024-03-31"},
		{"P2Y", "", "2025-04-30", "2024"},
		{"P2Y", "2024-02-29", "2022-02-27", "2020-02-29"},
		{"P2Y", "2024-02-29", "2022-02-28", "2022-02-28"},
		{"year", "2020-07-01", "2024-06-30", "2023-07-01"},
		{"P14D", "2024-03-01", "2024-02-29", "2024-02-16"},
		{"P14D", "2024-03-01", "2024-02-16", "2024-02-16"},
		{"P14D", "2024-03-01", "2024-03-14", "2024-03-01"},
		{"P14D", "2024-03-01", "2024-03-15", "2024-03-15"},
		{"P14D", "", "1969-12-31", "1969-12-18"},
		{"P1W", "", "2024-01-01", "2023-12-28"},
		{"P1W", "1970-01-05", "2024-01-07", "2024-01-01"},
		{"P1W", "1970-01-05", "2024-01-08", "2024-01-08"},
		{"P2W", "2024-03-01", "2024-02-29", "2024-02-16"},
		{"P7D", "1600-01-03", "2000-01-03", "2000-01-03"},
	} {
		o := RedupeOptions{Interval: tc.interval, Anchor: tc.anchor}
		if err := o.validateInterval(); err != nil {
			t.Fatal(err)
		}
		date, err := time.Parse(time.DateOnly, tc.date)
		if err != nil {
			t.Fatal(err)
		}
		if got := o.period(date); got != tc.want || !managedPeriod(got) {
			t.Errorf("%s anchored at %q on %s: got %q, want %q", tc.interval, tc.anchor, tc.date, got, tc.want)
		}
	}
}

func TestInvalidAnchor(t *testing.T) {
	for _, anchor := range []string{"2023-02-29", "2024-1-1", "2024-01-01T00:00:00Z", "2024-01-01T00:00:00.1", "2024-01-01T12:30", "2024-01-01T24:00:00"} {
		o := RedupeOptions{Anchor: anchor}
		if o.validateInterval() == nil {
			t.Errorf("accepted anchor %q", anchor)
		}
	}
}

func TestTimedPeriods(t *testing.T) {
	for _, tc := range []struct{ spec, anchor, date, want string }{
		{"PT1S", "", "1969-12-31T23:59:59.999Z", "1969-12-31T235959"},
		{"PT1H30M", "2024-01-01T06:15:30", "2024-01-01T07:45:29Z", "2024-01-01T061530"},
		{"PT1H30M", "2024-01-01T06:15:30", "2024-01-01T08:45:30+01:00", "2024-01-01T074530"},
		{"P1D", "2024-01-01T12:00:00", "2024-01-01T11:59:59Z", "2023-12-31T120000"},
		{"P1M", "2024-01-31T06:00:00", "2024-02-29T05:59:59Z", "2024-01-31T060000"},
		{"P1M", "2024-01-31T06:00:00", "2024-02-29T06:00:00Z", "2024-02-29T060000"},
		{"P1M1D", "2024-01-31", "2024-03-01T00:00:00Z", "2024-03-01"},
		{"P1M1D", "2024-01-31", "2024-04-01T23:59:59Z", "2024-03-01"},
		{"P1M1D", "2024-01-31", "2024-04-02T00:00:00Z", "2024-04-02"},
		{"P1M1D", "2024-01-31", "2023-12-29T23:59:59Z", "2023-11-28"},
		{"P1M1D", "2024-01-31", "2023-12-30T00:00:00Z", "2023-12-30"},
		{"P1Y2M3DT4H5M6S", "2020-01-01T01:02:03", "2021-03-04T05:07:09Z", "2021-03-04T050709"},
		{"P1Y2M3DT4H5M6S", "2020-01-01T01:02:03", "2021-03-04T05:07:08Z", "2020-01-01T010203"},
		{"P1Y6M", "2020-01-01", "2021-07-01T00:00:00Z", "2021-07"},
	} {
		o := RedupeOptions{Interval: tc.spec, Anchor: tc.anchor}
		if err := o.validateInterval(); err != nil {
			t.Fatal(err)
		}
		date, err := time.Parse(time.RFC3339Nano, tc.date)
		if err != nil {
			t.Fatal(err)
		}
		if got := o.period(date); got != tc.want || !managedPeriod(got) {
			t.Errorf("%s from %s at %s: got %q, want %q", tc.spec, tc.anchor, tc.date, got, tc.want)
		}
	}
}
