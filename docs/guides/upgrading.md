---
title: Migration notes
---

## Upgrading from v9 to v10

### Check automation that relies on exit status

Normal validation now accepts complete records with descriptive or
relationship defects, including missing target URIs, and unreadable embedded
HTTP or WARC fields. Warnings alone return exit status 0. Core headers,
framing and applicable integrity checks remain mandatory. Use
`warc validate --strict` to reject these warnings. Avoid `--lenient` for integrity checks.

By default, `warc repair` preserves these blocks. Request embedded line ending
changes explicitly with `--only=syntax` or `--only=warc-fields`. An explicit
repair that cannot be performed safely still fails. Deduplication now reports
independent validation errors even on record types excluded from duplicate detection.

### Replace deprecated repair flags

`warc convert warc` and `warc dedup` no longer accept `--repair` or `-R`.
Both commands ignore the old `repair` configuration key and `WARC_REPAIR`
environment variable. Update jobs that relied on those settings to request
repairs explicitly.

- Replace `warc convert warc --repair` with `warc repair --output-dir DIR`
  using the same writer settings and inputs. Both preserve each source
  record's WARC version by default.
- Replace `warc dedup --repair` with `warc dedup --add-missing-digests`
  when only digest labels are missing. For other corrections, run
  `warc repair` first and deduplicate the verified output.

Use [the preservation guide](./archive-inputs.md#read-damaged-warc-files)
for minimum fields, warning categories and block comparisons. Keep the
original files and the logs from each stage.
Use fresh output and index directories for repair, WARC conversion and
deduplication when upgrading. Validation rescans when its policy changes.
Cached results retain counts without replaying
individual log entries or hooks.

### Update Go imports

Change the module requirement and imports from
`github.com/nationallibraryofnorway/warchaeology/v9` to
`github.com/nationallibraryofnorway/warchaeology/v10` and run `go mod tidy`.
Code passing gowarc values to warchaeology must also use `gowarc/v7`.

If you register individual CLI commands in Go, replace
`cmd/convert/warc.NewCmdRepair()` with `cmd/repair.NewCmdRepair()`.
Use `NewCmdConvertWarc()` for conversion. The `Repair` field on
`ConvertWarcOptions` has been removed.

## Upgrading from v8 to v9.0.0

### Update the Go module path

Change imports from `github.com/nationallibraryofnorway/warchaeology/v8`
to `github.com/nationallibraryofnorway/warchaeology/v9`. Replace the v8
requirement in `go.mod` with
`github.com/nationallibraryofnorway/warchaeology/v9 v9.0.0` and run
`go mod tidy`.

### Choose an output version

`warc convert warc` now defaults to `--warc-version=preserve`, including
when using the deprecated `--repair` flag. Mixed inputs retain each record's
1.0 or 1.1 version. Generated records without a source use 1.1.
Specify `--warc-version=1.1` to keep the v8 conversion default.
`warc repair` already defaults to preservation. ARC and NEDLIB conversion
still default to 1.1.

With `--keep-index`, `warc convert warc` checks the requested version
against the saved checkpoint. Use a fresh index and output directory when
switching between `preserve`, `1.0` and `1.1`, or when resuming a v8 conversion
whose checkpoint omitted the output version.

### Check recovery warnings in automated workflows

In v8, a successful tail drop or salvage returned 1. In v9, `warc repair`,
`warc convert warc` and `warc convert arc` log the action at WARN and return
0 if there are no other errors. Successful actions no longer contribute to
the error totals or the close-input hook's `WARC_ERROR_COUNT`. Recovered
inputs still receive no clean checkpoint.

If your workflow uses exit status to detect lost records, keep the default
`--incomplete-tail=reject` or inspect the `dropped`, `salvaged` and
`skippedBytes` summary counters. Skipped gaps under `--force`, unresolved
validation errors and processing failures still return 1.

For record-aligned gzip WARCs, `drop` can now discard a final member with
corrupt DEFLATE data or a failed trailer checksum. Review the
[final member checks](./archive-inputs.md#example-of-a-corrupt-final-gzip-member)
before enabling this policy.

## Upgrading from v7 to v8.0.0

### Update Go dependencies and callers

Change the import prefix from `github.com/nationallibraryofnorway/warchaeology/v7`
to `github.com/nationallibraryofnorway/warchaeology/v8`. In `go.mod`, replace
the v7 requirement with `github.com/nationallibraryofnorway/warchaeology/v8 v8.0.0`
and run `go mod tidy`.
Code passing gowarc values to warchaeology must also use `gowarc/v7`.

If you embed the CLI, replace `cmd.NewWarcCommand()` with
`app := cmd.NewApplication(version, commit, date)`. Configure arguments and
streams on `app.Root`, then call `app.Execute()` or `app.ExecuteContext(ctx)`
so the application releases its logging resources on return.

Direct callers of the `cat`, `ls`, `validate`, `dedup` and conversion options
must now pass a context to `Run(ctx)`. Pass the Cobra command to
`ToConvertWarcOptions(cmd)` when constructing WARC conversion options.

### Move FTP sources to local storage

Warchaeology no longer reads or retrieves archives over FTP. Download the
archives first and pass local paths in place of the FTP endpoint and remote
paths. Remove `--ftp-pool-size` and any `ftp-endpoints` configuration.
Rebuild capture indexes that reference FTP sources using the local paths
so replay and retrieval can locate the archives.

Archived `ftp://` target URIs remain valid record data and need no changes.

### Repair exit status and version preservation

`warc repair` now preserves each source record's WARC version, including
mixed 1.0 and 1.1 inputs. Use `--warc-version 1.1` for the previous output
default or `--warc-version 1.0` to force 1.0. Generated records without a
source default to 1.1. The deprecated `convert warc --repair` retains its
output version default.

Both repair modes log verified corrections as warnings. Unresolved validation
errors, skipped bytes, dropped or salvaged records and processing failures
give exit status 1. Safely processed output may still be published. Keep
the originals and inspect the logs before promoting the output.

Repair preserves malformed HTTP requests byte for byte and warns when
the embedded request cannot be parsed. A requested operation that needs
an unavailable payload digest still fails. Ordinary validation can report
the retained request as an error. Repair never rewrites an archived URI
to make it parseable.

### Selective repair

**An unresolved validation error outside the selection still gives exit
status 1.** It counts toward the input hook's `WARC_ERROR_COUNT`. A
missing optional digest is allowed. A missing mandatory record ID is an
error even when only digest repair was requested.

| Category | Action |
| --- | --- |
| `legacy-chunked-digest` | Correct only verified historical chunked HTTP payload digests. |
| `incorrect-digests` | Replace calculable mismatches, including historical labels. |
| `missing-digests` | Add absent block and applicable payload labels. |
| `syntax` | Correct supported syntax errors such as missing carriage returns. |
| `content-length` | Correct lengths when block boundaries are known. |
| `missing-record-id` | Generate missing WARC record IDs. |
| `warc-fields` | Repair embedded field line endings when all fields parse safely. |

Repeat `--only` or separate categories with commas. For example,
`--only=syntax,content-length --only=missing-record-id` selects three
operations. YAML accepts a list such as `only: [syntax, content-length]`.
`WARC_ONLY=syntax,content-length` selects the same operations.
Duplicates and order do not change the selection or checkpoint identity.
Use fresh indexes and output directories when changing the selection.

Selective repair preserves each WARC version and field order, appending
generated fields. Serialization can normalize header whitespace, casing,
folding and line endings. Digest-only operations use the reader's calculated
hashes and preserve archived HTTP bytes. The reader needs a usable WARC
length to locate the block. Repair cannot infer ambiguous record boundaries.
A valid zero-padded length such as `03` for three bytes stays unchanged.
A short separator between records is a validation error even when both
records can be read and written safely.
A block edit also updates affected lengths and existing digests. Logs identify
the triggering repair and any pre-existing mismatch. The summary counts
corrected records in `repaired`, verified historical corrections in
`legacyChunkedDigests`, explicit actions in `repairs`, dependent
changes in `dependentRepairs` and unrelated findings in `unselected`.
`categories` includes both explicit and dependent changes.

Selective repair requires `--warc-version preserve` and `--incomplete-tail reject`.
Omit `--strict`, `--lenient` and `--force`.

### Retained indexes

After upgrading from v7.0, start with fresh indexes and output directories
for `repair`, `convert warc`, `convert arc` and `dedup`. These commands reject
checkpoints made with the previous reader settings. Repair also checks the
repair policy version, selected operations and output WARC version.

Validation uses separate cached results for each reader profile, including
legacy digest recognition. It rescans inputs when the profile changes.
WACZ indexing also includes the reader profile in its source fingerprint.

### Migrate historical chunked digests

For original captures without existing revisit links, create empty output
directories and run the following commands in order. Stop on any nonzero
exit. Keep the originals and logs.

```sh
warc validate --legacy-chunked-digest originals/
warc repair --only=legacy-chunked-digest --one-to-one --output-dir repaired/ originals/
warc validate repaired/
warc dedup --output-dir deduplicated/ repaired/
```

The compatibility option accepts only a verified match against the stored
chunked HTTP body. Validation warns without changing the input. Repair
updates the label to cover the transfer-decoded entity, preserving HTTP
framing and content encoding. It leaves unrelated mismatches unresolved.
Missing IDs and digests remain absent. Unrestricted repair can replace
**any** mismatched digest. Recalculating a label cannot establish historical integrity.

Only `validate` accepts `--legacy-chunked-digest`, the YAML setting
`legacy-chunked-digest: true` or `WARC_LEGACY_CHUNKED_DIGEST=true`.
For repair use `only: legacy-chunked-digest` or
`WARC_ONLY=legacy-chunked-digest`. Deduplication requires standard labels.

For previously deduplicated collections, [recover donors and their
revisits together](dedup-audit.md#recover-historical-chunked-payload-digests).
A record-level rewrite cannot update references in other files.

## Upgrading from v6 to v7.0.0

### Update Go imports

Warchaeology v6.0.0 still declared the Go module path
`github.com/nationallibraryofnorway/warchaeology/v5`. Update your module
requirements and imports directly to `github.com/nationallibraryofnorway/warchaeology/v7`.
The ARC and NEDLIB readers now use
`github.com/nationallibraryofnorway/gowarc/v6` types in place of gowarc v3.

### Check gzip layouts

Earlier versions could silently omit records after the first in a shared gzip
member. Recheck original inputs if their compression layout is uncertain.
A successful earlier audit, index or rewrite alone cannot establish completeness.
The default reader now rejects shared or split records. [Recompress those inputs](archive-inputs.md#read-warcs-with-shared-or-split-gzip-members)
into one gzip member per record and rebuild affected outputs and indexes in
fresh locations. Validation rescans older checkpoints. Use fresh work and
output directories for retained conversion and deduplication runs.

### Rebuild retained state

Use fresh index and output directories for deduplication, WARC and ARC conversion,
repair and period reconstruction. The new reader checks framing differently, and
validation will rescan inputs with older checkpoints. Rebuild capture indexes
if you need the updated handling of malformed HTTP.

For subsequent runs, keep the same reading and selection settings when
resuming retained output, including the same `--incomplete-tail` policy. For example, switching from a lenient conversion
to a strict one requires a fresh run.

### Restart period rewrites with a fresh index and destination

The streaming `redupe` policy changes donor selection and the completion
fingerprint. Start a new index and output directory for the first run after
upgrading. The default is one input worker. Increase `--concurrency` when
the choice of the first eligible donor may vary.

### Update audit, repair and rewrite scripts

By default, `warc audit` now checks references. Add `--verify-payloads` for
payload verification and detailed findings. Add `--manifest` to `warc redupe`
if your workflow consumes `manifest.jsonl`.

| Existing invocation | Current workflow |
| --- | --- |
| `convert warc --repair` or `convert warc -R` | Use `repair FILE/DIR ... --output-dir DIR` with the same writer settings. |
| `dedup --repair` or `dedup -R` | Use `dedup --add-missing-digests` if only labels are missing. Use a separate `repair` pass when corrected record bytes or labels should influence donor selection. |
| `audit COLLECTION --repair-to DIR` | Use `recover COLLECTION --output-dir DIR`. Keep the report, originals and backup arguments. |
| `redupe --audit` followed by a clean rewrite | Use the preview report to inspect dependencies and add `--verify-payloads` for verified rewrite counts. The rewrite builds a fresh scratch inventory. Start with fresh index and output directories when upgrading from an older ledger. |

The compatibility period for the deprecated conversion and deduplication repair flags ended in v10. See [Replace deprecated repair flags](#replace-deprecated-repair-flags).

## Upgrading from v5 to v6

### Archive paths are literal

The `zip://`, `tar://`, and `tgz://` prefixes now select only the archive format.
Everything after the prefix is a literal filesystem path.

| Previous intent | New spelling |
| --- | --- |
| Open a filename containing a space | `"zip://my archive.zip"` |
| Open a filename containing the literal text `%20` | `zip://my%20archive.zip` |
| Open an absolute path | `zip:///var/data/archive.zip` |

Query-like text, fragments, userinfo-like text, and ports are no longer
discarded from archive filenames. For example, `zip://archive.zip#backup`
now opens `archive.zip#backup`, not `archive.zip`. URL normalization is no
longer applied to these paths.

Malformed TAR input and unsupported entry types now return errors instead of
being silently accepted or failing through the former adapter's error paths.
The supported TAR entry types are regular files and directories.

### FTP input removal

Download the archives or mount them locally before running Warchaeology.
Replace FTP endpoints with [local archive paths](archive-inputs.md) and remove
`ftp-endpoints` and `ftp-pool-size` from configuration. Reindex previously
FTP-backed sources from their new locations to restore retrieval. Archived
`ftp://` target URIs remain readable.

### Retained deduplication indexes

The deduplication index now uses a new encoding for digest keys and revisit
references, and tracks whether the referenced output has been completed.
Existing nonempty digest indexes from v5 are rejected.

If you retained a deduplication index with `--keep-index`, start the next run
with a fresh `--index-dir` and output directory. A donor is a record that stores
the payload referenced by a revisit record. The new index registers donors
from that run; it does not carry forward references from the old index.
Existing WARC files remain unchanged.

`validate`, `convert arc`, `convert nedlib`, `convert warc` and `dedup` also use
Badger to retain file-processing status with `--keep-index`. That application
format is unchanged. The deduplication rebuild requirement comes from the
changed digest-index format, not simply the Badger v3-to-v4 dependency update.

### Dedup donor indexes and historical output

Start a new dedup run with a fresh index directory and a fresh output directory. The donor key now includes the record type and a verified payload digest. Retained indexes created under older rules can contain unsuitable donors, and old processed-file checkpoints can skip the inputs you need to rebuild. Existing WARC output can be audited directly. See the [collection audit and recovery guide](./dedup-audit.md).
