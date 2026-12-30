// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/badgeropts"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/diskspace"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/filewalker"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/inventory"
	"github.com/spf13/afero"
)

// Run tracks the scan coverage and findings for one inventory.
type Run struct {
	Inventory   *inventory.Store
	Summary     Summary
	Failed      bool
	headers     *referenceAudit
	sources     map[string]*referenceFile
	concurrency int
}

// Open creates an audit run with an open inventory. Call Scan to read the WARCs.
func Open(dir string) (*Run, error) {
	records, err := inventory.Open(badgeropts.DefaultOptions(dir).WithLogger(nil), inventory.AuditEvidence)
	if err != nil {
		return nil, err
	}
	return &Run{Inventory: records, Summary: Summary{Complete: true, Counts: map[string]int{}}}, nil
}

func (a *Run) Close() error { return a.Inventory.Close() }

// Scan reads each selected WARC into the inventory and records incomplete coverage.
func (a *Run) Scan(ctx context.Context, roots ...string) error {
	if a.headers != nil {
		for _, root := range roots {
			if err := a.headers.scan(ctx, root, a.concurrency); err != nil {
				return err
			}
		}
		a.Summary = a.headers.summary
		a.Failed = a.headers.failed
		for _, file := range a.headers.files {
			locator, err := filewalker.SourceLocator(afero.NewOsFs(), file.path)
			if err != nil {
				return err
			}
			file.locator = locator
			a.sources[locator] = file
		}
		if a.headers.needsURI {
			return a.BuildURIIndex(ctx)
		}
		return nil
	}
	for _, root := range roots {
		before := a.Summary.Files
		if err := a.scanRoot(ctx, root); err != nil {
			return err
		}
		if a.Summary.Files == before {
			a.Failed = true
			a.Summary.Complete = false
			if err := a.AddFinding(Finding{Status: "empty-input", File: root, Detail: "no WARC files found"}); err != nil {
				return err
			}
		}
	}
	return nil
}

func IsWARCPath(p string) bool {
	p = strings.ToLower(p)
	return strings.HasSuffix(p, ".warc") || strings.HasSuffix(p, ".warc.gz")
}

func (a *Run) scanRoot(ctx context.Context, root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if walkErr == nil {
			if d.Type()&os.ModeSymlink != 0 {
				info, err := os.Stat(path)
				if err != nil || info.IsDir() {
					a.Failed = true
					a.Summary.Complete = false
					return a.AddFinding(Finding{Status: "unreadable", File: rel, Detail: "directory or broken symlink excluded"})
				}
			}
			if d.IsDir() || !IsWARCPath(path) {
				return nil
			}
			a.Summary.Files++
			if !d.Type().IsRegular() {
				walkErr = errors.New("archive is not a regular file")
			} else {
				osfs := afero.NewOsFs()
				locator, err := filewalker.SourceLocator(osfs, path)
				if err != nil {
					return err
				}
				if err := a.Inventory.Put("x/local/"+inventory.HashString(locator), rel); err != nil {
					return err
				}
				_, walkErr = a.Inventory.ScanFile(ctx, osfs, path, func(*inventory.Entry) error { return nil })
			}
		}
		if diskspace.Exhausted(walkErr) {
			return fmt.Errorf("%s: %w", path, walkErr)
		}
		if walkErr != nil {
			a.Failed = true
			a.Summary.Complete = false
			return a.AddFinding(Finding{Status: "unreadable", File: rel, Detail: walkErr.Error()})
		}
		return nil
	})
}
