---
title: Migration notes
---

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

Legacy repair settings in flags and configuration retain their behavior during the compatibility period and emit deprecation notices on stderr. Enabling both dedup flags applies legacy repair once.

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

### FTP URLs select endpoints only

Move remote paths out of the URL and into command arguments:

```shell
# Old form: the URL path was silently ignored.
warc ls --input-file 'ftp://user:password@example.org/archives/2025'

# New form:
warc ls --input-file 'ftp://user:password@example.org' --recursive archives/2025
```

FTP URLs accept an empty path or `/`, both selecting the login directory.
Other paths, queries, and fragments are rejected. FTP endpoints use
`net/url` with explicit hostname and port checks, rather than WHATWG browser
repair. Credentials are decoded exactly once; a literal `+` remains a plus
sign.

WARC URI validation and derived hostname output retain their WHATWG behavior.
Stored URI headers are preserved.

See [Archive and FTP inputs](archive-inputs.md) for runnable usage examples.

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
