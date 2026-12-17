// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package arcreader

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/nationallibraryofnorway/gowarc/v3"
	"github.com/nationallibraryofnorway/warchaeology/v5/internal/timestamp"
)

type unmarshaler struct {
	opts       []gowarc.WarcRecordOption
	LastOffset int64
	version    int
	gz         *gzip.Reader
}

func NewUnmarshaler(opts ...gowarc.WarcRecordOption) gowarc.Unmarshaler {
	u := &unmarshaler{
		opts: opts,
	}
	return u
}

func (u *unmarshaler) Unmarshal(b *bufio.Reader) (gowarc.WarcRecord, int64, []error, error) {
	isGzip, r, offset, err := u.searchNextRecord(b)
	if err == io.EOF {
		return nil, offset, nil, err
	}
	if err != nil {
		return nil, offset, nil, fmt.Errorf("could not parse ARC record: %w", err)
	}

	l, err := r.ReadString('\n')
	if err != nil {
		return nil, 0, nil, fmt.Errorf("could not parse ARC record: %w", err)
	}

	var validation []error
	var wr gowarc.WarcRecord
	if strings.HasPrefix(l, "filedesc://") {
		wr, validation, err = u.parseFileHeader(r, l)
	} else {
		wr, validation, err = u.parseRecord(r, l)
	}

	if err == nil {
		delimiter, readErr := r.ReadByte()
		switch {
		case readErr == io.EOF && !isGzip:
			// Some uncompressed ARCs omit the final delimiter.
		case readErr != nil:
			err = fmt.Errorf("could not read ARC record delimiter: %w", readErr)
		case delimiter != '\n':
			err = fmt.Errorf("invalid ARC record delimiter %q", delimiter)
		}
	}
	if isGzip {
		// Drain the member to verify its checksum.
		extra, trailerErr := io.Copy(io.Discard, r)
		if err == nil && extra > 0 {
			err = fmt.Errorf("unexpected %d bytes after ARC record delimiter in gzip member", extra)
		}
		err = errors.Join(err, trailerErr, u.gz.Close())
	}
	if err != nil && wr != nil {
		err = errors.Join(err, wr.Close())
		wr = nil
	}

	return wr, offset, validation, err
}

func (u *unmarshaler) searchNextRecord(b *bufio.Reader) (bool, *bufio.Reader, int64, error) {
	var offset int64
	isGzip := false
	var r *bufio.Reader
	var err error

	// Search for start of new record
	expectedRecordStartOffset := offset
	found := false

	for !found {
		var magic []byte
		magic, err = b.Peek(4)
		if err != nil {
			if err == io.EOF && (offset > 0 || len(magic) > 0) {
				offset += int64(len(magic))
				err = fmt.Errorf("unrecognized trailing ARC bytes: %w", io.ErrUnexpectedEOF)
			}
			return false, nil, offset, err
		}

		switch {
		case magic[0] == 0x1f && magic[1] == 0x8b:
			if u.gz == nil {
				u.gz, err = gzip.NewReader(b)
			} else {
				err = u.gz.Reset(b)
			}
			if err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return false, nil, offset, fmt.Errorf("invalid ARC gzip header: %w", err)
			}
			u.gz.Multistream(false)
			r = bufio.NewReader(u.gz)
			isGzip = true
			found = true

		case bytes.HasPrefix(magic, []byte("http")):
			fallthrough
		case bytes.HasPrefix(magic, []byte("file")):
			fallthrough
		case bytes.HasPrefix(magic, []byte("dns")):
			fallthrough
		case bytes.HasPrefix(magic, []byte("ftp")):
			r = b
			found = true

		default:
			if _, err = b.Discard(1); err != nil {
				return false, nil, offset, err
			}
			offset++
		}
	}

	if expectedRecordStartOffset != offset {
		err = fmt.Errorf("expected start of record at offset: %d, but record was found at offset: %d",
			expectedRecordStartOffset, offset)
	}

	return isGzip, r, offset, err
}

func (u *unmarshaler) parseFileHeader(r *bufio.Reader, l1 string) (gowarc.WarcRecord, []error, error) {
	var read int
	l2, err := r.ReadString('\n')
	if err != nil {
		return nil, nil, fmt.Errorf("could not parse ARC file header")
	}
	read += len(l2)

	verStr, _, ok := strings.Cut(l2, " ")
	if !ok {
		return nil, nil, fmt.Errorf("could not parse version from ARC file header: missing space")
	}
	v, err := strconv.Atoi(verStr)
	if err != nil {
		return nil, nil, fmt.Errorf("could not parse version from ARC file header: %w", err)
	}
	u.version = v

	var recordType gowarc.RecordType
	var url, contentType string
	var date time.Time
	var length int64

	switch u.version {
	case 1:
		recordType, url, _, date, contentType, length, err = u.parseUrlRecordV1(l1)
		if err != nil || recordType != gowarc.Warcinfo {
			return nil, nil, err
		}
	default:
		return nil, nil, fmt.Errorf("unknown ARC record version: %d", v)
	}

	l3, err := r.ReadString('\n')
	if err != nil {
		return nil, nil, fmt.Errorf("could not parse ARC record: %w", err)
	}
	read += len(l3)
	remaining := length - int64(read)
	if remaining < 0 {
		return nil, nil, errors.New("ARC file header exceeds declared length")
	}

	rb := gowarc.NewRecordBuilder(gowarc.Metadata, u.opts...)
	rb.AddWarcHeader(gowarc.WarcTargetURI, url)
	rb.AddWarcHeader(gowarc.ContentType, contentType)
	rb.AddWarcHeaderTime(gowarc.WarcDate, date)

	if _, err = rb.WriteString(l1 + l2 + l3); err != nil {
		if closeErr := rb.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, nil, err
	}

	n, err := rb.ReadFrom(io.LimitReader(r, remaining))
	if err == nil && n != remaining {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		if closeErr := rb.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, nil, err
	}

	wr, validation, err := rb.Build()

	return wr, validation, err
}

func (u *unmarshaler) parseRecord(r *bufio.Reader, l1 string) (gowarc.WarcRecord, []error, error) {
	var recordType gowarc.RecordType
	var url, ip, contentType string
	var date time.Time
	var length int64
	var err error

	switch u.version {
	case 1:
		recordType, url, ip, date, contentType, length, err = u.parseUrlRecordV1(l1)
		if err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, fmt.Errorf("unknown ARC record version: %d", u.version)
	}

	rb := gowarc.NewRecordBuilder(0, u.opts...)
	rb.SetRecordType(recordType)
	rb.AddWarcHeader(gowarc.WarcTargetURI, url)
	rb.AddWarcHeader(gowarc.ContentType, contentType)
	rb.AddWarcHeaderTime(gowarc.WarcDate, date)
	rb.AddWarcHeaderInt64(gowarc.ContentLength, length)
	rb.AddWarcHeader(gowarc.WarcIPAddress, ip)

	n, err := rb.ReadFrom(io.LimitReader(r, length))
	if err == nil && n != length {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		if closeErr := rb.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, nil, err
	}

	return rb.Build()
}

func (u *unmarshaler) parseUrlRecordV1(l string) (gowarc.RecordType, string, string, time.Time, string, int64, error) {
	reg := regexp.MustCompile(`([^ ]*) ([^ ]*) (\d*) ([^ ]*) (\d*)`)
	subs := reg.FindStringSubmatch(l)
	if len(subs) < 4 {
		return 0, "", "", time.Time{}, "", 0, fmt.Errorf("could not parse ARC record from: %s", l)
	}
	url := subs[1]
	ip := subs[2]
	d := subs[3]
	date, err := timestamp.Parse14(d)
	if err != nil {
		return 0, "", "", time.Time{}, "", 0, err
	}
	contentType := subs[4]
	length, err := strconv.ParseInt(subs[5], 10, 64)
	if err != nil {
		return 0, "", "", time.Time{}, "", 0, fmt.Errorf("could not parse ARC record: %w", err)
	}

	recordType := gowarc.Response

	switch {
	case strings.HasPrefix(url, "http"):
		contentType = "application/http;msgtype=response"
	case strings.HasPrefix(url, "dns:"):
		contentType = "text/dns"
		recordType = gowarc.Resource
	case strings.HasPrefix(url, "filedesc://"):
		recordType = gowarc.Warcinfo
	default:
		recordType = gowarc.Resource
	}

	return recordType, url, ip, date, contentType, length, nil
}
