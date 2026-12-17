---
title: Reorganize archives by time interval
---

`warc redupe` groups records by their WARC-Date in UTC and deduplicates within
each period. Revisit payloads are resolved so each output period can be replayed
independently.

| `--interval` | Output directory | Example |
| --- | --- | --- |
| `year` (default) | `YYYY` | `2025` |
| `month` | `YYYY-MM` | `2025-03` |
| `day` | `YYYY-MM-DD` | `2025-03-14` |

## Choose a period length and start date

Use an ISO 8601 period such as `P1Y6M` (18 months), `P1DT6H` (30 hours)
or `PT1H30M` (90 minutes). In `PnYnMnDTnHnMnS`, omit unused components
and include `T` only for clock units. For example, `P1M` is one month and
`PT1M` is one minute. Use nonnegative whole numbers with a positive total.
Weeks use the separate form `PnW`. The aliases `year`, `month` and `day`
are equivalent to `P1Y`, `P1M` and `P1D`.

Set `--anchor YYYY-MM-DDThh:mm:ss` to place a boundary at a specific UTC
time. A date alone means midnight UTC. The default is `1970-01-01T00:00:00`.
Periods extend in both directions, so captures before the anchor are included.
Weeks span seven days from the anchor, starting on Thursday by default.
For Monday boundaries, use `--interval P1W --anchor 1970-01-05`.

```sh
warc redupe --interval P3M --anchor 2020-02-01 \
  --one-to-one --output-dir quarters/ --recursive sources/
```

This creates periods starting in February, May, August and November.
A capture at `2020-01-31T23:59:59Z` goes into `2019-11/`. One at
`2020-02-01T00:00:00Z` goes into `2020-02/`. Each period includes its start
and excludes the start of the next period.

Directories use the period start. For boundaries at midnight, year intervals
starting on January 1 use `YYYY`, month intervals starting on the first use
`YYYY-MM`, and other intervals use `YYYY-MM-DD`. If the anchor or interval
requires a time of day, every directory uses `YYYY-MM-DDThhmmss`. For example,
`--interval PT1H30M --anchor 2024-01-01T06:15:00` creates directories such
as `2024-01-01T061500/` and `2024-01-01T074500/`.

Each boundary is calculated from the original anchor. For the nth boundary,
shift the calendar by n times the years and months, then add n times the days,
hours, minutes and seconds. For example, `P1M1D` from January 31, 2024
gives March 1 and April 2 as its next two boundaries.

When the anchor day is missing, the boundary falls on the last day of that
month. A monthly interval anchored on January 31 therefore starts on February
28 or 29 and then March 31. Use the same interval and anchor for preview and
rewrite. Changing either setting requires a fresh output and index directory.

## Example: preview and build a yearly collection

```sh
warc redupe --audit --recursive --report preview.json sources/

warc redupe --recursive --index-dir work/ \
  --output-dir yearly/ --report execution.json sources/
```

For a December response and a January revisit to that response, the preview counts
a cross-period dependency for January. If January needs a donor, the rewrite
materializes the first eligible January capture as a full record. Later captures
can refer to it, subject to `--min-size-gain`.

Supply `--verify-payloads` to the preview for verified rewrite counts. Preview
reports are for inspection. Every rewrite creates a fresh temporary index while reading the source records.

## Keep source filenames

Use `--one-to-one` (or `--name-generator=identity`) to write one WARC per
input in each UTC period it contributes to. For example, if `batch.warc`
contains captures from 2022 and 2023, the default compression produces
`2022/batch.warc.gz` and `2023/batch.warc.gz`. You can change the prefix and
compression. File size limits and writer rotation are disabled.

Deduplication still spans all files in a period. A deferred revisit goes back
into its source's output and may appear later in the file. If every record
is an alias, the output contains just the generated warcinfo record.
Both preview and rewrite reject two inputs that would use the same filename
in the same period.

## Preserve the input collection

There are deliberately **no record, MIME, status, or date filters** in this
command. Supply all source WARCs, including any older files needed to resolve
revisits. Requests, metadata, source warcinfo records, and other contextual records
are retained. Exactly repeated records with the same ID become one logical output
record. When `--manifest` is enabled, every occurrence gets a provenance
entry. Conflicting records with the same ID are errors; IDs are never silently reassigned.

Traversal follows the usual source-list, archive-input, suffix, symlink, and
`--recursive` options. These options define which files constitute the supplied
collection; `redupe` cannot discover missing donor files outside that collection.
A hook requesting that an input file be skipped is an error, not silent success.
Put the output directory outside source directories.

## Audit first

```sh
warc redupe --audit --report audit.json --recursive sources/
warc redupe --audit --verify-payloads --report verified.json --recursive sources/
```

The default preview reads WARC headers, checks reference chains, and reports
selected records and dependency links by period. Repeated references count
separately. Duplicate IDs with matching reference metadata are treated as
aliases. The preview leaves payloads unchecked and omits rewrite size estimates.

With `--verify-payloads`, the preview reconstructs and hashes payloads. It checks
each link's declared digest, compares record fingerprints for duplicate IDs,
and computes full-record, revisit, and uncompressed payload expansion counts
using the same donor policy as the writer. The JSON report goes to standard output
unless you supply `--report`.

Missing or ambiguous targets, conflicting IDs, cycles, chains longer than 32
records, invalid metadata, and unsupported dependencies produce a nonzero exit.
Only identical-payload revisit profiles from WARC 1.0/1.1 are supported.
Server-not-modified/304 reconstruction and segmented records are unsupported.
A 304 response is never reconstructed by attaching another capture's body.

## Rewrite and restart

```sh
warc redupe --output-dir yearly --index-dir working-index \
  --report transformation.json --recursive sources/
```

By default, `redupe` reads one file at a time, sorting input paths
lexically. Date-prefixed paths help it encounter older donors early.
Records stay in input order within a file during the scan. The UTC
`WARC-Date` determines the destination, even when dates are out of order.

The scan registers each source location in a temporary Badger index. It
writes full captures directly from the reader and reopens donor records as
needed to reconstruct revisits. Each period has its own donors, keyed by
record type and verified SHA-256 payload digest. A full capture can serve
as a donor after its write succeeds. Capture IDs, dates, URLs and
capture-specific HTTP headers survive reconstruction.

Use `--concurrency` to read and reconstruct multiple files in parallel.
The first eligible write wins, so donor selection and preview counts can
vary with worker scheduling. A period can contain multiple full captures
of the same payload. Every generated revisit points directly to a full
record in that period.

When a donor has yet to appear, the worker saves the revisit location
and continues reading. References that use only a URI and date also wait
until the scan finishes so all exact matches are known. The report counts
these records under `deferredRevisits`. Redupe retries them once against
the complete source index. WARC 1.0 URI comparisons ignore enclosing angle
brackets while preserving the original headers. If several records match the
exact URI and timestamp, a rewrite or verified preview uses the revisit digest
to select a unique candidate. Full payloads are measured on demand. Header-only
preview still reports ambiguity. A remaining failure produces a warning with
the source, offset, record ID, period and target. The command exits nonzero
and withholds affected periods. A conflicting ID discovered late also
blocks publication of periods that depend on it.

Each period is written into a hidden staging directory. Up to four periods
have active writers at once. Returning to a closed period starts a fresh WARC
and appends to its manifest. After closing the writers and checking hook
results, `redupe` scans the staged headers to check
WARC framing, record counts and locations, and direct references to full donors
in the same period. It computes file checksums during that scan. With
`--verify-payloads`, it also verifies the staged payload bytes against those
measured during writing. A period with blocking findings stays unpublished.
Other periods can still finish when the findings are confined to one period.

A published period contains its WARCs and `completion.json` with settings,
source identity, counts, and file checksums. Add `--manifest` for a
`manifest.jsonl` with the action and output location for every source
occurrence, including aliases.

To restart, repeat the same command with the same inputs, writer settings, and
output directory. `redupe` scans the sources again, skipping writes for existing
periods. Before publication it compares the new source hashes and settings
with the completed periods and verifies their output checksums. It keeps matching
completed periods and rebuilds an interrupted period. An explicit `--index-dir` also lets the next run find the interrupted
staging directory. Use a fresh index and output directory when upgrading from
an earlier ledger format. Keep source files immutable for the duration of
the run.

Output hooks run against staging files, before publication, and must not move or
remove those files. Hook failures block publication. Cancellation joins input
workers and closes readers, writers, and databases.

## Index and replay

Generate CDXJ with the existing index command:

```sh
warc index --index-file yearly/2023.cdxj yearly/2023/
```

Point your replay system at that index and only the corresponding period's WARC
directory. `integration/redupe_replay.py` demonstrates `redupe → index → pywb`
with three isolated years, same-period and cross-period revisits, and revisit chains:

```sh
WARC_BINARY=/path/to/warc python integration/redupe_replay.py
```

The script requires pywb 2.11.1 and warcio. It verifies original payloads and
capture-specific HTTP headers after deleting the source WARC.
