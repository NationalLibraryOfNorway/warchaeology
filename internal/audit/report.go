// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
)

type Finding struct {
	Digest    string `json:"digest,omitempty"`
	NewOffset *int64 `json:"newOffset,omitempty"`
	Status    string `json:"status"`
	File      string `json:"file"`
	Offset    int64  `json:"offset"`
	ID        string `json:"recordId,omitempty"`
	Target    string `json:"target,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

func (f Finding) Resolved() bool {
	switch f.Status {
	case "output-consistent", "original-verified", "pre-existing-revisit", "reference-resolved":
		return true
	}
	return false
}

type Summary struct {
	Mode        string         `json:"mode,omitempty"`
	Destination string         `json:"recoveryDirectory,omitempty"`
	Verified    *Summary       `json:"afterRecovery,omitempty"`
	Files       int            `json:"filesExamined"`
	Revisits    int            `json:"revisitsExamined"`
	Missing     int            `json:"distinctMissingTargets"`
	Complete    bool           `json:"scanComplete"`
	Counts      map[string]int `json:"counts"`
}

func (a *Run) AddFinding(f Finding) error {
	a.Summary.Counts[f.Status]++
	if a.headers != nil && f.Resolved() {
		return nil
	}
	return a.storeFinding(f)
}

func (a *Run) storeFinding(f Finding) error {
	key := fmt.Sprintf("x/audit-finding/%s/%s/%020d/%s", inventory.HashString(f.Target), inventory.HashString(f.File), f.Offset, f.Status)
	return a.Inventory.Put(key, f)
}

func (a *Run) WriteReport(w io.Writer) error {
	if _, err := io.WriteString(w, "{\"summary\":"); err != nil {
		return err
	}
	if err := json.MarshalEncode(jsontext.NewEncoder(w), a.Summary); err != nil {
		return err
	}
	if _, err := io.WriteString(w, ",\"records\":["); err != nil {
		return err
	}
	first := true
	err := a.Inventory.VisitPrefix("x/audit-finding/", func(data []byte) error {
		if !first {
			if _, err := io.WriteString(w, ",\n"); err != nil {
				return err
			}
		}
		first = false
		_, err := w.Write(data)
		return err
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "]}\n")
	return err
}
