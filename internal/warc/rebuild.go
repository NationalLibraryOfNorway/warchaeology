// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package warc

import (
	"errors"
	"fmt"
	"slices"

	"github.com/nationallibraryofnorway/gowarc/v7"
)

// RebuildOptions controls version and block preservation when rewriting records.
type RebuildOptions struct {
	PreserveVersion bool
	BuilderOptions  []gowarc.WarcRecordOption
}

func (o RebuildOptions) CheckVersion(warcRecord gowarc.WarcRecord) error {
	if o.PreserveVersion && warcRecord.Version() != gowarc.V1_0 && warcRecord.Version() != gowarc.V1_1 {
		return fmt.Errorf("cannot preserve unsupported WARC version %v", warcRecord.Version())
	}
	return nil
}

type Builder func(gowarc.WarcRecord, []gowarc.WarcRecordOption) gowarc.WarcRecordBuilder

// Rebuild copies the original block into a builder with the requested header policy.
func (o RebuildOptions) Rebuild(warcRecord gowarc.WarcRecord, raw bool, builder Builder) (gowarc.WarcRecord, []error, error) {
	ioReader, err := warcRecord.Block().RawBytes()
	if err != nil {
		return nil, nil, err
	}
	opts := o.BuilderOptions
	if o.PreserveVersion {
		opts = append(slices.Clip(opts), gowarc.WithVersion(warcRecord.Version()))
	}
	if raw {
		opts = append(slices.Clip(opts), gowarc.WithSkipParseBlock(), gowarc.WithAddMissingDigest(false))
	}
	b := builder(warcRecord, opts)
	if _, err := b.ReadFrom(ioReader); err != nil {
		return nil, nil, errors.Join(err, b.Close())
	}
	return b.Build()
}
