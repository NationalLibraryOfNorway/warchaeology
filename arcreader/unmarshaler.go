// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package arcreader

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/nationallibraryofnorway/gowarc/v7"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
)

type unmarshaler struct {
	opts    []gowarc.WarcRecordOption
	retain  bool
	version int
	gz      *gzip.Reader
}

func NewUnmarshaler(opts ...gowarc.WarcRecordOption) *unmarshaler {
	u := &unmarshaler{
		opts: opts,
	}
	return u
}

// Track physical EOF separately from the end of a single gzip member.
type gzipSource struct {
	input *bufio.Reader
	err   error
}

func (s *gzipSource) Read(p []byte) (int, error) {
	n, err := s.input.Read(p)
	if err != nil {
		s.err = err
	}
	return n, err
}

func (s *gzipSource) ReadByte() (byte, error) {
	b, err := s.input.ReadByte()
	if err != nil {
		s.err = err
	}
	return b, err
}

func incomplete(stage gowarc.FramingStage, expected, actual int64) *gowarc.IncompleteRecordError {
	return &gowarc.IncompleteRecordError{Stage: stage, Expected: expected, Actual: actual, Err: fmt.Errorf("incomplete %s: %w", stage, io.ErrUnexpectedEOF)}
}

func (u *unmarshaler) Unmarshal(b *bufio.Reader) (gowarc.WarcRecord, int64, []error, error) {
	magic, err := b.Peek(2)
	if err != nil && (err != io.EOF || len(magic) == 0) {
		return nil, 0, nil, err
	}
	r := b
	var source *gzipSource
	if magic[0] == 0x1f && (len(magic) == 1 || magic[1] == 0x8b) {
		source = &gzipSource{input: b}
		if u.gz == nil {
			u.gz, err = gzip.NewReader(source)
		} else {
			err = u.gz.Reset(source)
		}
		if err != nil {
			if source.err == io.EOF && (err == io.EOF || err == io.ErrUnexpectedEOF) {
				tail := incomplete(gowarc.GzipHeader, -1, -1)
				tail.Final = true
				return nil, 0, nil, tail
			}
			return nil, 0, nil, fmt.Errorf("invalid ARC gzip header: %w", err)
		}
		u.gz.Multistream(false)
		r = bufio.NewReader(u.gz)
	}
	wr, validation, err := u.readRecord(r, source)
	if source != nil {
		if err == nil {
			extra, readErr := io.Copy(io.Discard, r)
			switch {
			case extra != 0:
				err = fmt.Errorf("unexpected %d bytes after ARC record delimiter in gzip member", extra)
			case readErr == io.ErrUnexpectedEOF && source.err == io.EOF:
				n := wr.Block().Size()
				err = incomplete(gowarc.GzipTrailer, n, n)
			default:
				err = readErr
			}
		}
		closeErr := u.gz.Close()
		// Close may repeat the decompressor's read error.
		repeatedEOF := closeErr == io.ErrUnexpectedEOF && source.err == io.EOF && errors.Is(err, io.ErrUnexpectedEOF)
		if closeErr != nil && !repeatedEOF {
			err = errors.Join(err, closeErr)
		}
	}
	if tail, ok := err.(*gowarc.IncompleteRecordError); ok {
		switch {
		case source == nil || source.err == io.EOF:
			tail.Final = true
		case source.err != nil:
			err = errors.Join(err, source.err)
		default:
			_, next := b.Peek(1)
			if next != nil && next != io.EOF {
				err = errors.Join(err, next)
			}
			tail.Final = next == io.EOF
		}
		if u.retain && tail.Final {
			return wr, 0, validation, err
		}
	}
	if err != nil && wr != nil {
		if closeErr := wr.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		wr = nil
	}
	return wr, 0, validation, err
}

func ended(err error, src *gzipSource) bool {
	return err == io.EOF || (err == io.ErrUnexpectedEOF && src != nil && src.err == io.EOF)
}

func (u *unmarshaler) readRecord(r *bufio.Reader, src *gzipSource) (gowarc.WarcRecord, []error, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if ended(err, src) {
			for _, prefix := range []string{"http://", "https://", "dns:", "ftp://"} {
				if len(line) > 0 && (strings.HasPrefix(line, prefix) || strings.HasPrefix(prefix, line)) {
					return nil, nil, incomplete("ARC header", -1, -1)
				}
			}
			err = fmt.Errorf("unrecognized trailing ARC bytes: %w", io.ErrUnexpectedEOF)
		}
		return nil, nil, fmt.Errorf("could not parse ARC record: %w", err)
	}
	var wr gowarc.WarcRecord
	var validation []error
	if strings.HasPrefix(line, "filedesc://") {
		wr, validation, err = u.parseFileHeader(r, line)
	} else {
		wr, validation, err = u.parseRecord(r, line, src)
	}
	if err != nil {
		return wr, validation, err
	}
	delimiter, readErr := r.ReadByte()
	switch {
	case readErr == io.EOF && src == nil: // Historical plain ARC files can omit this delimiter.
	case ended(readErr, src):
		n := wr.Block().Size()
		err = incomplete("ARC delimiter", n, n)
	case readErr != nil:
		err = fmt.Errorf("could not read ARC record delimiter: %w", readErr)
	case delimiter != '\n':
		err = fmt.Errorf("invalid ARC record delimiter %q", delimiter)
	}
	return wr, validation, err
}

func (u *unmarshaler) parseFileHeader(r *bufio.Reader, l1 string) (gowarc.WarcRecord, []error, error) {
	var read int
	l2, err := r.ReadString('\n')
	if err != nil {
		return nil, nil, fmt.Errorf("could not parse ARC file header: %w", err)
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

	var url, contentType string
	var date time.Time
	var length int64

	switch u.version {
	case 1:
		_, url, _, date, contentType, length, err = u.parseUrlRecordV1(l1)
		if err != nil {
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

func (u *unmarshaler) parseRecord(r *bufio.Reader, l1 string, src *gzipSource) (gowarc.WarcRecord, []error, error) {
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

	rb := gowarc.NewRecordBuilder(recordType, u.opts...)
	rb.AddWarcHeader(gowarc.WarcTargetURI, url)
	rb.AddWarcHeaderTime(gowarc.WarcDate, date)
	rb.AddWarcHeader(gowarc.WarcIPAddress, ip)
	n, err := rb.ReadFrom(io.LimitReader(r, length))
	if err == nil && n == length {
		rb.AddWarcHeader(gowarc.ContentType, contentType)
		return rb.Build()
	}
	if err == nil || ended(err, src) {
		tail := incomplete("ARC block", length, n)
		if u.retain {
			// Keep a short HTTP message opaque until the shared raw rebuild.
			rb.AddWarcHeader(gowarc.ContentType, "application/octet-stream")
			wr, findings, buildErr := rb.Build()
			if buildErr != nil {
				return nil, findings, errors.Join(tail, buildErr)
			}
			wr.WarcHeader().Set(gowarc.ContentType, contentType)
			wr.WarcHeader().SetInt64(gowarc.ContentLength, length)
			return wr, findings, tail
		}
		err = tail
	}
	if closeErr := rb.Close(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	return nil, nil, err
}

var arcHeader = regexp.MustCompile(`^([^ ]+) ([^ ]+) (\d+) ([^ ]+) (\d+)\s*$`)

func (u *unmarshaler) parseUrlRecordV1(l string) (gowarc.RecordType, string, string, time.Time, string, int64, error) {
	subs := arcHeader.FindStringSubmatch(l)
	if len(subs) != 6 {
		return 0, "", "", time.Time{}, "", 0, errors.New("invalid ARC record header")
	}
	url := subs[1]
	if !strings.HasPrefix(url, "http") && !strings.HasPrefix(url, "file") && !strings.HasPrefix(url, "dns") && !strings.HasPrefix(url, "ftp") {
		return 0, "", "", time.Time{}, "", 0, errors.New("unrecognized ARC record")
	}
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
