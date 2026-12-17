// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package index

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	cdx "github.com/nationallibraryofnorway/warchaeology/v5/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/cdxstore"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/loader"
)

func (o *IndexOptions) exportPywb(ctx context.Context, db *cdxstore.DB) (err error) {
	out, err := cdx.NewOutput(o.stdout, o.output, o.format, o.tmpDir, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	records := loader.Loader{
		StorageRefResolver: db,
		TargetCaptures:     db.VisitCapturesByTarget,
		RecordLoader:       loader.FileStorageLoader{ValidateSource: db.ValidateArchiveSource},
	}
	files := make(map[string]string)
	register := func(c *cdx.Capture) error {
		filename, source := c.GetFilename(), c.GetSource()
		if previous, ok := files[filename]; ok && previous != source {
			return fmt.Errorf("ambiguous pywb archive filename %q; use unique filenames or --dir-root", filename)
		}
		files[filename] = source
		return nil
	}
	err = db.Scan(ctx, "", "", func(c *cdx.Capture) error {
		if len(c.GetExtraJson()) == 0 {
			return nil
		}
		if err := register(c); err != nil {
			return err
		}
		// pywb replays redirect revisits using their own HTTP headers.
		if c.GetSrt() == "revisit" && (c.GetHsc() < 300 || c.GetHsc() >= 400) {
			donor, err := records.RevisitDonor(ctx, c)
			if err != nil {
				return fmt.Errorf("resolve pywb revisit %s at %s: %w", c.GetUri(), c.GetRef(), err)
			}
			if err := register(donor); err != nil {
				return err
			}
			if err := setPywbOriginal(c, donor); err != nil {
				return err
			}
		}
		return out.WriteCapture(ctx, c)
	})
	if err != nil {
		return err
	}
	return out.Flush(ctx)
}

const (
	originalFilename = "orig.filename"
	originalOffset   = "orig.offset"
	originalLength   = "orig.length"
)

// pywbOriginal holds the location and resolved MIME type advertised on a revisit row.
type pywbOriginal struct {
	filename       string
	offset, length int64
	mime           string
}

// readPywbOriginal returns nil when the row has no original-location metadata.
// Partial locations still need hydration. Invalid or missing numbers are represented
// by -1 so they cannot match a donor at offset zero.
func readPywbOriginal(c *cdx.Capture) (*pywbOriginal, error) {
	fields, err := cdx.CDXJProperties(c)
	if err != nil {
		return nil, err
	}
	// pywb uses "-" for missing fields. A single populated field is enough
	// to recognize a partially hydrated row, even when the MIME is resolved.
	present := func(key string) bool {
		switch fields[key] {
		case nil, "", "-":
			return false
		default:
			return true
		}
	}
	if !present(originalFilename) && !present(originalOffset) && !present(originalLength) {
		return nil, nil
	}
	mime, _ := fields["mime"].(string)
	return &pywbOriginal{
		filename: fields.Filenames().Original,
		mime:     mime,
		offset:   originalNumber(fields[originalOffset]),
		length:   originalNumber(fields[originalLength]),
	}, nil
}

// originalNumber accepts both quoted decimals and exact JSON numbers from CDXJ.
func originalNumber(value any) int64 {
	var decimal string
	switch n := value.(type) {
	case string:
		decimal = n
	case jsontext.Value:
		decimal = string(n)
	}
	n, err := strconv.ParseInt(decimal, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// setPywbOriginal records the resolved MIME and donor location while preserving CDXJ extensions.
func setPywbOriginal(c, donor *cdx.Capture) error {
	fields, err := cdx.CDXJProperties(c)
	if err != nil {
		return err
	}
	// pywb uses the explicit original location when the row carries resolved MIME.
	fields["mime"] = donor.GetMct()
	fields[originalFilename] = donor.GetFilename()
	fields[originalOffset] = strconv.FormatInt(donor.GetOffset(), 10)
	fields[originalLength] = strconv.FormatInt(donor.GetRle(), 10)
	c.ExtraJson, err = json.Marshal(fields)
	return err
}
