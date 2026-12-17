// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	anchorLayout     = "2006-01-02T15:04:05"
	periodTimeLayout = "2006-01-02T150405" // Portable directory names without colons.
	daySeconds       = 86400
)

type interval struct {
	years, months, seconds int64
}

var intervalPattern = regexp.MustCompile(`^P(?:(?:(\d+)Y)?(?:(\d+)M)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?|(\d+)W)$`)

func parseInterval(spec string) (interval, error) {
	switch spec {
	case "year":
		return interval{years: 1}, nil
	case "month":
		return interval{months: 1}, nil
	case "day":
		return interval{seconds: daySeconds}, nil
	}
	match := intervalPattern.FindStringSubmatch(spec)
	if match == nil || strings.HasSuffix(spec, "T") {
		return interval{}, fmt.Errorf("invalid interval %q: use PnYnMnDTnHnMnS with whole numbers, PnW, year, month or day", spec)
	}
	var parts [7]int64
	for j, field := range match[1:] {
		if field == "" {
			continue
		}
		// Bound each component so conversion to months or seconds fits in int64.
		n, err := strconv.ParseInt(field, 10, 32)
		if err != nil || len(field) > 1 && field[0] == '0' {
			return interval{}, fmt.Errorf("invalid interval %q: invalid component %q", spec, field)
		}
		parts[j] = n
	}
	seconds := (parts[2]+7*parts[6])*daySeconds + parts[3]*3600 + parts[4]*60 + parts[5]
	i := interval{years: parts[0], months: parts[1], seconds: seconds}
	if i == (interval{}) {
		return interval{}, fmt.Errorf("invalid interval %q: period must be positive", spec)
	}
	return i, nil
}

func parseAnchor(spec string) (time.Time, error) {
	layout := time.DateOnly
	if len(spec) == len(anchorLayout) {
		layout = anchorLayout
	}
	anchor, err := time.Parse(layout, spec)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid anchor %q: use YYYY-MM-DD or YYYY-MM-DDThh:mm:ss in UTC", spec)
	}
	return anchor, nil
}

// start returns the inclusive UTC boundary containing date. Calculate the nth
// boundary from the anchor so short months never cause cumulative drift.
func (i interval) start(date, anchor time.Time) time.Time {
	date = date.UTC()
	elapsed := date.Unix() - anchor.Unix()
	months := i.years*12 + i.months
	if months == 0 {
		return time.Unix(anchor.Unix()+floorDiv(elapsed, i.seconds)*i.seconds, 0).UTC()
	}
	boundary := func(n int64) time.Time {
		shift := n * months
		year, month := anchor.Year()+int(shift/12), anchor.Month()+time.Month(shift%12)
		day := anchor.Day()
		if day > 28 {
			last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
			day = min(day, last.Day())
		}
		t := time.Date(year, month, day, anchor.Hour(), anchor.Minute(), anchor.Second(), 0, time.UTC)
		return time.Unix(t.Unix()+n*i.seconds, 0).UTC()
	}
	delta := int64(date.Year()-anchor.Year())*12 + int64(date.Month()-anchor.Month())
	n := floorDiv(delta, months)
	if i.seconds == 0 {
		start := boundary(n)
		if start.After(date) {
			return boundary(n - 1)
		}
		return start
	}

	// For mixed periods both components advance in the same direction.
	// Each alone bounds the number of steps, even for dates before the anchor.
	fixed := floorDiv(elapsed, i.seconds)
	lo, hi := min(0, max(n-1, fixed)), max(1, min(n, fixed)+1)
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if boundary(mid).After(date) {
			hi = mid
		} else {
			lo = mid
		}
	}
	return boundary(lo)
}

func floorDiv(delta, size int64) int64 {
	q := delta / size
	if delta%size < 0 {
		q--
	}
	return q
}

func (i interval) layout(anchor time.Time) string {
	switch {
	case anchor.Unix()%daySeconds != 0 || i.seconds%daySeconds != 0:
		return periodTimeLayout
	case i.seconds != 0:
		return time.DateOnly
	case i.months == 0 && anchor.YearDay() == 1:
		return "2006"
	case i.months != 0 && anchor.Day() == 1:
		return "2006-01"
	default:
		return time.DateOnly
	}
}
