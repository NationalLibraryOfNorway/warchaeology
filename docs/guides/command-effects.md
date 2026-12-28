---
title: What each command changes
---

Use `warc convert warc` to change compression or
drop a damaged final record while keeping each source record's WARC version.
Use `warc repair` when you also want to correct defects in earlier records.

The tables describe built-in behavior with default settings unless a flag
is shown. Use a separate output directory and keep the source archives.
External hooks and shell redirection can have additional effects.

## Repair or convert a WARC

| Behavior | [`warc repair`](../reference/cli/warc_repair.md) | [`warc convert warc`](../reference/cli/warc_convert_warc.md) |
| --- | --- | --- |
| Drop a corrupt final gzip member | With `--incomplete-tail=drop` | With `--incomplete-tail=drop` |
| Rebuild a truncated final record | With `--incomplete-tail=salvage` when safe | Same |
| Preserve each record's WARC version | Yes, by default | Yes, by default |
| Force all records to 1.0 or 1.1 | `--warc-version=1.0` or `1.1` | Same |
| Correct mismatched digests | Yes, using the record's own bytes | No automatic repair |
| Repair malformed WARC headers | Where the correction is unambiguous | No automatic repair |
| Update linked revisit records when a donor changes | No | No |
| Rewrite records and gzip the output | Yes. Use `--compress=false` for plain output | Same |
| Guarantee byte-for-byte output | No | No |

Both commands reject incomplete tails by default. See the
[corrupt gzip example](./archive-inputs.md#example-of-a-corrupt-final-gzip-member)
for the checks performed before dropping a record. A successful drop or
salvage logs a warning and returns 0 when there are no other errors.

For example, suppose a file starts with a WARC 1.0 record, continues with a
WARC 1.1 record and ends with a corrupt third gzip member. To keep the first
two versions in one output file, run the following command.

```sh
mkdir recovered
warc convert warc --one-to-one \
  --incomplete-tail=drop --output-dir recovered capture.warc.gz
```

The default `--warc-version=preserve` applies to each source record, including a salvaged record.
Generated records without a source, such as a new file-level `warcinfo`,
use 1.1. Rewriting can change header formatting, file references, compression
and byte offsets. Rebuild any index that points to the old offsets.

Use [selective repair](./upgrading.md#selective-repair) to limit corrections.
It requires `--incomplete-tail=reject`. The tables exclude the deprecated
`--repair` flag on `convert warc` and `dedup`.

## Other commands that write records

| Command | Records and WARC versions | Digests and headers | Compression and byte preservation |
| --- | --- | --- | --- |
| [`warc convert arc`](../reference/cli/warc_convert_arc.md) | Creates WARC records from ARC. Defaults to 1.1 | Builds WARC headers from ARC data | Gzip by default. New serialization |
| [`warc convert nedlib`](../reference/cli/warc_convert_nedlib.md) | Creates WARC records from a NEDLIB harvest. Defaults to 1.1 | Builds WARC headers from harvest data | Gzip by default. New serialization |
| [`warc dedup`](../reference/cli/warc_dedup.md) | Replaces eligible duplicate payloads with revisits. Keeps source versions | Writes revisit references, lengths and block digests. `--add-missing-digests` fills absent labels only | Gzip by default. Rewrites records |
| [`warc redupe`](./redupe.md) | Groups captures by period, expands or creates revisits and combines identical copies. Keeps source versions | Verifies payloads and rebuilds references within each period. No general header repair | Gzip by default. Rewrites records |
| [`warc recover`](./dedup-audit.md) | Stages a collection, restores missing donors and can replace faulty revisits. Uses the chosen source records' versions | Corrects supported payload digest and reference problems across records | Copies unchanged byte ranges. Rewrites edits in the file's compression format and writes restored donors to a plain WARC |
| [`warc cat`](../reference/cli/warc_cat.md) | Streams selected records in their source versions, or extracts headers or payloads | No repairs | Plain stdout by default. Optional per-record gzip. No byte-for-byte guarantee |

Of these commands, only `convert arc` accepts `--incomplete-tail`, for
confirmed truncation. It rejects corrupt DEFLATE data and checksum failures.
For `dedup` and `redupe`, the writer's version setting applies to generated
file metadata. It does not force every source record to that version.

## Inspection and reporting

These commands leave archive records, versions, headers, digests and compression
unchanged. They can write reports, logs or working indexes.

| Command | Result |
| --- | --- |
| `warc ls` | Lists selected record fields and offsets |
| `warc console` | Opens an interactive archive browser |
| `warc validate` | Reports record validation findings without correcting them |
| `warc audit` | Checks revisit references and optionally verifies payloads or compares originals |
| `warc redupe --audit` | Previews period dependencies and optionally verifies rewrite counts |
| `warc version` | Prints build and version information |
| `warc help`, `warc convert`, `warc zipnum` | Show command or subcommand help when invoked without an operation |
| `warc completion` | Prints a completion script for Bash, Fish, PowerShell or Zsh |

## Indexes and serving

These commands leave source archive bytes unchanged. They can create, update
or delete [index data](./capture-indexes.md).

| Command | What it writes or changes |
| --- | --- |
| `warc index` | Exports or converts capture indexes, populates a database or builds a full-text index |
| `warc index hydrate` | Writes an index with verified payload locations for revisits |
| `warc index backup` | Backs up the offline database and full-text index. Excludes source archives |
| `warc index restore` | Restores an offline backup into a new directory |
| `warc index compact` | Reclaims storage in the offline index database |
| `warc index reset` | Clears the selected index database |
| `warc zipnum build` | Creates a cluster from sorted CDXJ files |
| `warc zipnum add` | Creates a new cluster incorporating additional sorted CDXJ rows |
| `warc zipnum merge` | Combines two clusters into a new cluster |
| `warc zipnum repartition` | Writes a new cluster with different partitions |
| `warc serve` | Serves queries and replay. Depending on configuration, builds indexes or accepts [collection and capture index edits](./writable-captures.md) |
