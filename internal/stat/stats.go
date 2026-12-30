// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package stat

import (
	"fmt"
)

type Stats struct {
	WarningCounts
	RepairCounts
	Files            int
	Records          int64
	Errors           int64
	Duplicates       int64
	Repaired, Legacy int64
}

func NewStats() *Stats {
	return &Stats{}
}

func (s *Stats) String() string {
	return fmt.Sprintf("files: %d, records: %d, errors: %d, duplicates: %d", s.Files, s.Records, s.Errors, s.Duplicates)
}

func (s *Stats) Merge(result Result) {
	s.Files++
	w := result.WarningCounts()
	s.Warnings += w.Warnings
	s.RawBlocks += w.RawBlocks
	s.MetadataWarnings += w.MetadataWarnings
	s.RelationshipWarnings += w.RelationshipWarnings
	s.UnverifiedPayloadDigests += w.UnverifiedPayloadDigests
	c := result.RepairCounts()
	s.Repairs += c.Repairs
	s.DependentRepairs += c.DependentRepairs
	s.Unselected += c.Unselected
	if len(c.Categories) > 0 && s.Categories == nil {
		s.Categories = map[string]int64{}
	}
	for k, n := range c.Categories {
		s.Categories[k] += n
	}
	s.Repaired += result.Repaired()
	s.Legacy += result.Legacy()
	s.Records += result.Records()
	s.Errors += result.ErrorCount()
	s.Duplicates += result.Duplicates()
}
