// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package stat

import (
	"encoding"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// RepairCounts is persisted after the original varint counters.
type RepairCounts struct {
	Repairs, DependentRepairs, Unselected int64
	Categories                            map[string]int64
}

func (c *RepairCounts) Count(category string, dependent bool) {
	if dependent {
		c.DependentRepairs++
	} else {
		c.Repairs++
	}
	if c.Categories == nil {
		c.Categories = map[string]int64{}
	}
	c.Categories[category]++
}

// WarningCounts tracks preservation findings separately from repairs and errors.
type WarningCounts struct {
	Warnings, RawBlocks, UnverifiedPayloadDigests int64
	MetadataWarnings, RelationshipWarnings        int64
}

// WarningAttrs keeps file summaries and totals consistent across commands.
func (w WarningCounts) WarningAttrs() slog.Attr {
	return slog.GroupAttrs("", slog.Int64("warnings", w.Warnings), slog.Int64("rawBlocks", w.RawBlocks),
		slog.Int64("unverifiedPayloadDigests", w.UnverifiedPayloadDigests), slog.Int64("metadataWarnings", w.MetadataWarnings),
		slog.Int64("relationshipWarnings", w.RelationshipWarnings))
}

type counters struct {
	RepairCounts
	WarningCounts
}

type Result interface {
	WarningCounts() *WarningCounts
	RepairCounts() *RepairCounts
	fmt.Stringer
	error
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
	Log(fileNum int) string
	Name() string
	IncrRecords()
	IncrDuplicates()
	IncrRepaired()
	IncrLegacy()
	Repaired() int64
	Legacy() int64
	AddError(err error)
	Records() int64
	ErrorCount() int64
	Errors() []error
	Duplicates() int64
	SetHash(hash string)
	Hash() string
}

func (r *result) RepairCounts() *RepairCounts   { return &r.counts.RepairCounts }
func (r *result) WarningCounts() *WarningCounts { return &r.counts.WarningCounts }

type result struct {
	counts           counters
	fileName         string
	records          int64
	errorCount       int64
	errors           []error
	duplicates       int64
	repaired, legacy int64
	hash             string
}

func NewResult(fileName string) Result {
	return &result{fileName: fileName}
}

func (r *result) Name() string {
	return r.fileName
}

func (r *result) IsValid() bool {
	return r.errorCount == 0
}

func (r *result) IncrRecords() {
	r.records++
}

func (r *result) IncrDuplicates() {
	r.duplicates++
}

func (r *result) IncrRepaired()   { r.repaired++ }
func (r *result) IncrLegacy()     { r.legacy++ }
func (r *result) Repaired() int64 { return r.repaired }
func (r *result) Legacy() int64   { return r.legacy }

func (r *result) AddError(err error) {
	r.errors = append(r.errors, err)
	r.errorCount++
}

func (r *result) Records() int64 {
	return r.records
}

func (r *result) ErrorCount() int64 {
	return r.errorCount
}

func (r *result) Duplicates() int64 {
	return r.duplicates
}

func (r *result) Errors() []error {
	return r.errors
}

func (r *result) Error() string {
	if len(r.errors) == 0 {
		return ""
	}
	sb := strings.Builder{}
	for i, e := range r.errors {
		if i > 0 {
			sb.WriteByte('\n')
		}
		_, _ = fmt.Fprintf(&sb, "   %s", e)
	}
	return sb.String()
}

func (r *result) String() string {
	return fmt.Sprintf("%s: records: %d, errors: %d, duplicates: %d", r.fileName, r.records, r.ErrorCount(), r.duplicates)
}

func (r *result) Log(fileNum int) string {
	return fmt.Sprintf("%06d %s", fileNum, r.String())
}

func (r *result) SetHash(hash string) {
	r.hash = hash
}

func (r *result) Hash() string {
	return r.hash
}

func (r *result) UnmarshalBinary(data []byte) error {
	// Previous checkpoints have just the first three counters.
	r.counts = counters{}
	r.repaired, r.legacy = 0, 0
	for i, dst := range []*int64{&r.records, &r.duplicates, &r.errorCount, &r.repaired, &r.legacy} {
		if i == 3 && len(data) == 0 {
			return nil
		}
		v, n := binary.Varint(data)
		if n <= 0 {
			return fmt.Errorf("invalid file stats counter %d", i)
		}
		*dst = v
		data = data[n:]
	}
	if len(data) > 0 {
		return json.Unmarshal(data, &r.counts)
	}
	return nil
}

func (r *result) MarshalBinary() ([]byte, error) {
	buf := make([]byte, 0, binary.MaxVarintLen64*5)
	for _, v := range []int64{r.records, r.duplicates, r.errorCount, r.repaired, r.legacy} {
		buf = binary.AppendVarint(buf, v)
	}
	if r.counts.Repairs+r.counts.DependentRepairs+r.counts.Unselected+r.counts.Warnings > 0 {
		extra, err := json.Marshal(r.counts)
		return append(buf, extra...), err
	}
	return buf, nil
}
