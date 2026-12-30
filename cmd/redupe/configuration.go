// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package redupe

import (
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/bytesize"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/warcwriterconfig"
)

// RedupeConfiguration contains the effective settings shared by the report and the inventory fingerprint.
type RedupeConfiguration struct {
	OneToOne          bool          `json:"one_to_one,omitzero"`
	VerifyPayloads    bool          `json:"verify_payloads"`
	Manifest          bool          `json:"manifest"`
	Interval          string        `json:"interval"`
	Anchor            string        `json:"anchor,omitzero"`
	Policy            string        `json:"policy"`
	MinimumSizeGain   bytesize.Size `json:"min_size_gain"`
	Recursive         bool          `json:"recursive"`
	FollowSymlinks    bool          `json:"symlinks"`
	Suffixes          []string      `json:"suffixes"`
	InputHook         string        `json:"input_hook"`
	CloseInputHook    string        `json:"close_input_hook"`
	FileSize          bytesize.Size `json:"file_size"`
	Compress          bool          `json:"compress"`
	CompressionLevel  int           `json:"compression_level"`
	ConcurrentWriters int           `json:"concurrent_writers"`
	Prefix            string        `json:"prefix"`
	WarcVersion       string        `json:"warc_version"`
	Flush             bool          `json:"flush"`
	OpenOutputHook    string        `json:"open_output_hook"`
	CloseOutputHook   string        `json:"close_output_hook"`
}

const deduplicationPolicy = "utc-period-stream-v4-gowarc5"

func (o *RedupeOptions) configuration() RedupeConfiguration {
	var writer warcwriterconfig.WarcWriterOptions
	switch {
	case o.WriterConfig != nil:
		writer = o.WriterConfig.Options()
	case o.previewWriter != nil:
		writer = *o.previewWriter
	default:
		writer = *warcwriterconfig.DefaultWarcWriterOptions()
	}

	return RedupeConfiguration{
		Interval:          o.Interval,
		Anchor:            o.Anchor,
		OneToOne:          writer.OneToOneWriter,
		VerifyPayloads:    o.VerifyPayloads,
		Manifest:          o.Manifest,
		Policy:            deduplicationPolicy,
		MinimumSizeGain:   o.MinimumSizeGain,
		Recursive:         o.FileWalker.Recursive,
		FollowSymlinks:    o.FileWalker.FollowSymlinks,
		Suffixes:          o.FileWalker.Suffixes,
		InputHook:         o.OpenInputFileHook.Path(),
		CloseInputHook:    o.CloseInputFileHook.Path(),
		FileSize:          writer.MaxFileSize,
		Compress:          writer.Compress,
		CompressionLevel:  writer.CompressionLevel,
		ConcurrentWriters: writer.ConcurrentWriters,
		Prefix:            writer.FilePrefix,
		WarcVersion:       writer.WarcVersion,
		Flush:             writer.Flush,
		OpenOutputHook:    writer.OpenOutputFileHook,
		CloseOutputHook:   writer.CloseOutputFileHook,
	}
}
