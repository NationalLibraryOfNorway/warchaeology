// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package auditcommand

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/audit"
)

type Workspace struct {
	Dir        string
	Collection *audit.Run
	Originals  *audit.Run
}

func OpenWorkspace() (*Workspace, error) {
	dir, err := os.MkdirTemp("", "warc-audit-*")
	if err != nil {
		return nil, err
	}
	return &Workspace{Dir: dir}, nil
}

func (w *Workspace) Close() error {
	var err error
	if w.Originals != nil {
		err = w.Originals.Close()
	}
	if w.Collection != nil {
		err = errors.Join(err, w.Collection.Close())
	}
	return errors.Join(err, os.RemoveAll(w.Dir))
}

func (w *Workspace) Scan(ctx context.Context, collectionRoot, originalsRoot string) error {
	var err error
	w.Collection, err = audit.Open(filepath.Join(w.Dir, "collection"))
	if err != nil {
		return err
	}
	if err := w.Collection.Scan(ctx, collectionRoot); err != nil {
		return err
	}

	if originalsRoot == "" {
		return nil
	}
	w.Originals, err = audit.Open(filepath.Join(w.Dir, "originals"))
	if err != nil {
		return err
	}
	if err := w.Originals.Scan(ctx, originalsRoot); err != nil {
		return err
	}
	if !w.Originals.Summary.Complete {
		w.Collection.Summary.Complete = false
		w.Collection.Failed = true
		return w.Collection.AddFinding(audit.Finding{Status: "unreadable-originals", File: originalsRoot})
	}
	return nil
}

func (w *Workspace) WriteReport(path string, out io.Writer) error {
	var err error
	if path != "" {
		f, openErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if openErr != nil {
			return openErr
		}
		err = errors.Join(w.Collection.WriteReport(f), f.Sync(), f.Close())
	} else {
		err = w.Collection.WriteReport(out)
	}

	// An incomplete scan still produces a report explaining the failure.
	if w.Collection.Failed {
		err = errors.Join(err, errors.New("collection audit has unresolved findings or incomplete coverage"))
	}
	return err
}
