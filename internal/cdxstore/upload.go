// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cdxstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"uuid"

	"github.com/dgraph-io/badger/v4"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/badgeropts"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/cdx"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/storagecodec"
	"github.com/nationallibraryofnorway/warchaeology/v10/internal/timestamp"
)

const deletedCapture = "!deleted"

type Rejection struct {
	Line  int    `json:"line"`
	Error string `json:"error"`
}
type UploadResult struct {
	Accepted    int         `json:"accepted"`
	Rejected    int         `json:"rejected"`
	Diagnostics []Rejection `json:"diagnostics,omitempty"`
	Report      string      `json:"report,omitempty"`
}
type UploadOptions struct {
	CheckKey func(key string, line int64) (skip bool, err error)
	SkipBad  bool
	Delete   bool
	MaxLine  int
	Reject   func(Rejection) error
}

const stageKeyPrefix = "upload-stage/"

func (d *DB) recoverUploadStages(ctx context.Context) error {
	return d.kv.Scan(ctx, stageKeyPrefix, stageKeyPrefix+"\xff", func(key string, _ []byte) error {
		name := strings.TrimPrefix(key, stageKeyPrefix)
		if !filepath.IsLocal(name) || filepath.Base(name) != name || !strings.HasPrefix(name, ".upload-") {
			return fmt.Errorf("invalid upload staging directory %q", name)
		}
		return d.removeUploadStage(ctx, name)
	})
}

func (d *DB) removeUploadStage(ctx context.Context, name string) error {
	if err := os.RemoveAll(filepath.Join(d.dir, name)); err != nil {
		return err
	}
	return d.kv.Delete(ctx, stageKeyPrefix+name)
}

// Upload stages on disk before publication. A durable marker publishes all
// versions together. Journal references permit bounded, idempotent reclamation.
//
// Validation, staging and publication have distinct cleanup boundaries.
func (d *DB) Upload(ctx context.Context, r io.Reader, o UploadOptions) (UploadResult, error) {
	if o.MaxLine == 0 {
		o.MaxLine = 1 << 20
	}
	return d.upload(ctx, o, func(stage func(io.Reader) error) error { return stage(r) })
}

// ImportIndex stages a local index without the HTTP row limit. The caller
// closes its input and runs its hooks before returning from readInput.
// Only a successful return allows the staged rows to be published.
func (d *DB) ImportIndex(ctx context.Context, readInput func(stage func(io.Reader) error) error, checkKey func(string, int64) (bool, error)) error {
	if !d.IndexOnly() {
		return errors.New("standalone index import requires an index-only catalogue")
	}
	_, err := d.upload(ctx, UploadOptions{CheckKey: checkKey}, readInput)
	return err
}

func (d *DB) upload(ctx context.Context, o UploadOptions, readInput func(func(io.Reader) error) error) (result UploadResult, err error) {
	if d.readOnly {
		return result, ErrReadOnly
	}
	ctx, done, err := d.operation(ctx)
	if err != nil {
		return result, err
	}
	defer done()
	dir, err := os.MkdirTemp(d.dir, ".upload-")
	if err != nil {
		return result, err
	}
	name := filepath.Base(dir)
	if err := d.kv.Put(ctx, stageKeyPrefix+name, []byte{1}); err != nil {
		return result, errors.Join(err, os.Remove(dir))
	}
	defer func() { err = errors.Join(err, d.removeUploadStage(context.WithoutCancel(ctx), name)) }()
	// Keep large URL hints, dictionary entries and capture values in the value log
	// so a single accepted row fits in a staging transaction.
	stage, err := badger.Open(badgeropts.DefaultOptions(dir).WithLogger(nil).WithSyncWrites(false).WithMemTableSize(16 << 20).WithValueThreshold(32 << 10).WithBlockCacheSize(8 << 20).WithValueLogFileSize(16 << 20))
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, stage.Close()) }()
	id := "upload-" + uuid.NewV7().String()
	if err := readInput(func(r io.Reader) error {
		return d.stageUpload(ctx, stage, id, r, o, &result)
	}); err != nil {
		return result, err
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = lockContext(ctx, &d.mutationMu); err != nil {
		return result, err
	}
	defer d.mutationMu.Unlock()
	if err = lockContext(ctx, &d.visibility); err != nil {
		return result, err
	}
	err = d.recoverUploads(ctx)
	d.visibility.Unlock()
	if err != nil {
		return result, err
	}
	published := false
	defer func() {
		if !published {
			_ = d.cleanUpload(context.WithoutCancel(ctx), id, false)
		}
	}()
	dirtyPackages := map[string]bool{}
	delta := int64(0)
	ops := make([]mutation, 0, 256)
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		e := d.batch(ctx, ops)
		ops = ops[:0]
		return e
	}
	err = stage.View(func(tx *badger.Txn) error {
		err := scanCaptures(ctx, tx, "", "c/", "c0", dir, func(base string, b []byte) error {
			incoming, e := decodeCapture(base, b)
			if e != nil {
				return e
			}
			suffix := " " + timestamp.Format14(incoming.GetSts().AsTime()) + "."
			exists := false
			match := func(old *cdx.Capture) error {
				if old.GetOffset() != incoming.GetOffset() || old.GetFilename() != incoming.GetFilename() {
					return nil
				}
				if old.GetSource() != "" {
					canonical, err := cdx.CaptureURLKey(old.GetUri(), old.GetMethod(), old.GetRequestBody())
					if err != nil || canonical != incoming.GetSsu() {
						return nil
					}
				} else if old.GetSsu() != incoming.GetSsu() {
					return nil
				}
				if old.GetSource() == "" && !o.Delete {
					exists = true
					return nil
				}
				parents, err := packageAncestors(old.GetSource())
				if err != nil {
					return err
				}
				for _, parent := range parents {
					dirtyPackages[parent] = true
				}
				old.Generation = id
				old.Srt = deletedCapture
				encoded, e := storagecodec.Encode(old)
				if e != nil {
					return e
				}
				oldBase := captureBase(old)
				ops = append(ops, mutation{key: oldBase + id, value: encoded}, mutation{key: uploadJournal(id, oldBase), value: []byte(oldBase)})
				delta--
				if len(ops) >= 256 || batchBytes(ops) >= 1<<20 {
					return flush()
				}
				return nil
			}
			prefix := incoming.GetSsu() + suffix
			if e = d.Scan(ctx, prefix, prefix+"\xff", match); e != nil {
				return e
			}
			if !d.indexOnly {
				if err := d.scanUploadHints(ctx, tx, base, suffix, match); err != nil {
					return err
				}
			}
			if !o.Delete {
				if !exists {
					delta++
				}
				ops = append(ops, mutation{key: base + id, value: b}, mutation{key: uploadJournal(id, base), value: []byte(base)})
			}
			if len(ops) >= 256 || batchBytes(ops) >= 1<<20 {
				if e = flush(); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return flush()
	})
	if err != nil {
		return result, err
	}
	if err = lockContext(ctx, &d.visibility); err != nil {
		return result, err
	}
	defer d.visibility.Unlock()
	count, err := d.count(ctx)
	if err != nil {
		return result, err
	}
	publication := []mutation{{key: "u/" + id, value: []byte{1}}, {key: countKey, value: []byte(strconv.FormatInt(count+delta, 10))}}
	for locator := range dirtyPackages {
		publication = append(publication, mutation{key: "package-dirty/" + identity(locator), value: []byte{1}})
	}
	if err = d.batch(ctx, publication); err != nil {
		return result, err
	}
	published = true
	// Cleanup failures do not undo an acknowledged publication. Reopening retries
	// this journal; the committed versions remain queryable until reclaimed.
	_ = d.cleanUpload(context.WithoutCancel(ctx), id, true)
	return result, nil
}

func (d *DB) stageUpload(ctx context.Context, stage *badger.DB, id string, r io.Reader, o UploadOptions, result *UploadResult) error {
	reader := bufio.NewReader(r)
	var decoder cdx.RowDecoder
	line := 0
	for {
		raw, oversize, readErr := readUploadLine(ctx, reader, o.MaxLine)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
		line++
		var c *cdx.Capture
		var e error
		if oversize {
			e = ErrLineTooLong
		} else {
			c, e = decoder.Decode(raw, true)
			if e == nil && c == nil {
				continue
			}
		}
		if e != nil {
			rejection := Rejection{line, e.Error()}
			result.Rejected++
			if o.Reject != nil {
				if err := o.Reject(rejection); err != nil {
					return err
				}
			}
			if len(result.Diagnostics) < 100 {
				result.Diagnostics = append(result.Diagnostics, rejection)
			}
			if !o.SkipBad {
				return fmt.Errorf("line %d: %w", line, e)
			}
			continue
		}
		if o.CheckKey != nil {
			skip, err := o.CheckKey(c.GetSsu(), int64(line))
			if err != nil {
				return err
			}
			if skip {
				continue
			}
		}
		c.Generation = id
		if o.Delete {
			c.Srt = deletedCapture
		}
		b, e := storagecodec.Encode(c)
		if e != nil {
			return e
		}
		key := captureBase(c)
		err := stage.Update(func(tx *badger.Txn) error {
			// An exported WACZ row may carry a different spelling of the
			// same URL. Retain it as a lookup hint, never as the upload identity.
			stored, _, _ := bytes.Cut(raw, []byte{decoder.Delimiter()})
			if !d.indexOnly {
				for _, alt := range []string{string(stored), cdx.TrailingSlashKey(c.GetUri(), c.GetSsu())} {
					if alt == "" || alt == c.GetSsu() {
						continue
					}
					hint := "hint/" + identity(key) + "/" + identity(alt)
					if err := tx.Set([]byte(hint), []byte(alt)); err != nil {
						return err
					}
				}
			}
			item, e := lookupCaptureItem(tx, "", key)
			if e == nil {
				return item.Value(func(previous []byte) error {
					if !bytes.Equal(previous, b) {
						return fmt.Errorf("line %d: conflicting values for capture identity", line)
					}
					return nil
				})
			}
			if !errors.Is(e, badger.ErrKeyNotFound) {
				return e
			}
			return mutateCapture(tx, "", mutation{key: key, value: b})
		})
		if err != nil {
			return err
		}
		result.Accepted++
	}
	return nil
}

func (d *DB) scanUploadHints(ctx context.Context, tx *badger.Txn, base, suffix string, match func(*cdx.Capture) error) error {
	hints := tx.NewIterator(badger.DefaultIteratorOptions)
	defer hints.Close()
	hintPrefix := []byte("hint/" + identity(base) + "/")
	for hints.Seek(hintPrefix); hints.ValidForPrefix(hintPrefix); hints.Next() {
		err := hints.Item().Value(func(hint []byte) error {
			prefix := string(hint) + suffix
			return d.Scan(ctx, prefix, prefix+"\xff", match)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) cleanUpload(ctx context.Context, id string, published bool) error {
	prefix := "j/" + id + "/"
	err := d.kv.Scan(ctx, prefix, prefix+"\xff", func(j string, base []byte) error {
		key := string(base) + id
		b, e := d.kv.Get(ctx, key)
		if e != nil {
			return e
		}
		ops := []mutation{{key: j, remove: true}, {key: key, remove: true}}
		if published {
			if e = d.kv.Scan(ctx, string(base), string(base)+"\xff", func(k string, v []byte) error {
				if k == key {
					return nil
				}
				old, e := decodeCapture(k, v)
				if e != nil {
					return e
				}
				visible, e := d.visible(ctx, old)
				if e != nil || !visible {
					return e
				}
				ops = append(ops, mutation{key: k, remove: true})
				if !d.indexOnly && needsTargetKey(old) {
					ops = append(ops, mutation{key: targetKey(old, k), remove: true})
				}
				if old.GetRid() != "" {
					ops = append(ops, mutation{key: recordKey(old), remove: true})
				}
				return nil
			}); e != nil {
				return e
			}
		}
		if published && len(b) > 0 {
			c, e := decodeCapture(key, b)
			if e != nil {
				return e
			}
			c.Generation = ""
			if c.GetSrt() == deletedCapture {
				ops = append(ops, mutation{key: string(base), remove: true})
			} else {
				b, e = storagecodec.Encode(c)
				if e != nil {
					return e
				}
				ops = append(ops, mutation{key: string(base), value: b})
			}
		}
		return d.batch(ctx, ops)
	})
	if err != nil {
		return err
	}
	return d.kv.Delete(ctx, "u/"+id)
}
func (d *DB) recoverUploads(ctx context.Context) error {
	// All journal keys for one upload are adjacent. Only one ID is retained.
	previous := ""
	err := d.kv.Scan(ctx, "j/", "j0", func(k string, _ []byte) error {
		id, _, _ := strings.Cut(k[2:], "/")
		if id == previous {
			return nil
		}
		previous = id
		b, e := d.kv.Get(ctx, "u/"+id)
		if e != nil {
			return e
		}
		return d.cleanUpload(ctx, id, len(b) > 0)
	})
	if err != nil {
		return err
	}
	// A crash after removing the final journal entry can leave a marker only.
	return d.kv.Scan(ctx, "u/", "u0", func(k string, _ []byte) error { return d.kv.Delete(ctx, k) })
}
func (d *DB) Export(ctx context.Context, w io.Writer) error {
	return d.Scan(ctx, "", "", func(c *cdx.Capture) error {
		b, e := cdx.Line(c)
		if e != nil {
			return e
		}
		_, e = w.Write(append(b, '\n'))
		return e
	})
}
func (d *DB) Backup(ctx context.Context, w io.Writer) error {
	ctx, done, e := d.operation(ctx)
	if e != nil {
		return e
	}
	defer done()
	d.visibility.RLock()
	defer d.visibility.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := d.kv.(*badgerKV).db.Backup(w, 0)
	return err
}

// Restore requires a new directory and never modifies an existing database.
func Restore(ctx context.Context, dir string, r io.Reader) error {
	return RestoreWithFulltext(ctx, dir, r, "")
}

// RestoreWithFulltext also installs a validated, staged full-text index when supplied.
func RestoreWithFulltext(ctx context.Context, dir string, r io.Reader, textDir string) (err error) {
	dir = filepath.Clean(dir)
	if err = os.MkdirAll(filepath.Dir(dir), 0750); err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0750); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("restore destination must not exist: %w", err)
	} else if err != nil {
		return err
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	db, err := badger.Open(badgeropts.DefaultOptions(dir).WithLogger(nil).WithSyncWrites(true))
	if err != nil {
		return err
	}
	err = db.Load(r, 16)
	if err == nil {
		err = db.View(func(tx *badger.Txn) error {
			item, e := tx.Get([]byte("!format"))
			if e != nil {
				return fmt.Errorf("backup lacks format metadata: %w; %s", e, rebuildInstructions)
			}
			return item.Value(func(b []byte) error {
				if !validFormat(string(b)) {
					return fmt.Errorf("incompatible backup format: %s", rebuildInstructions)
				}
				return nil
			})
		})
	}
	err = errors.Join(err, db.Close())
	if err != nil {
		return err
	}
	restored, err := Open(ctx, Options{Format: badgerFormat, Dir: dir})
	if err != nil {
		return err
	}
	if textDir != "" {
		err = os.Rename(textDir, filepath.Join(dir, "fulltext"))
	}
	err = errors.Join(err, restored.Close())
	complete = err == nil
	return err
}

func batchBytes(ops []mutation) int {
	n := 0
	for _, op := range ops {
		n += len(op.key) + len(op.value) + 32
	}
	return n
}

// Compact reclaims obsolete versions and value-log space. The CLI opens an
// exclusive offline handle so native indexing cannot compete with maintenance.
func (d *DB) Compact(ctx context.Context) error {
	if d.readOnly {
		return ErrReadOnly
	}
	ctx, done, err := d.operation(ctx)
	if err != nil {
		return err
	}
	defer done()
	d.mutationMu.Lock()
	defer d.mutationMu.Unlock()
	d.visibility.Lock()
	defer d.visibility.Unlock()
	if err = d.recoverUploads(ctx); err != nil {
		return err
	}
	db := d.kv.(*badgerKV).db
	if err = db.Flatten(2); err != nil {
		return err
	}
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		err = db.RunValueLogGC(.5)
		if errors.Is(err, badger.ErrNoRewrite) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

var ErrLineTooLong = errors.New("CDXJ line exceeds size limit")

func readUploadLine(ctx context.Context, r *bufio.Reader, maximum int) ([]byte, bool, error) {
	var line []byte
	oversize := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		fragment, err := r.ReadSlice('\n')
		if !oversize {
			if maximum > 0 && len(line)+len(fragment)-2 > maximum {
				oversize = true
				line = nil
			} else {
				line = append(line, fragment...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(fragment) == 0 && len(line) == 0 && !oversize {
			return nil, false, io.EOF
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		return line, oversize || (maximum > 0 && len(line) > maximum), nil
	}
}
