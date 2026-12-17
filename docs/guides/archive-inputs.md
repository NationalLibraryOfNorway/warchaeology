---
title: Archive and FTP inputs
---

These examples use shell quoting to keep spaces and punctuation in filenames.
Replace the sample filenames and server address with your own.

## Read a local archive

Pass archive files directly:

```shell
warc ls collection.zip
warc validate collection.tar.gz
```

The archive's extension selects the format: `.zip` and `.wacz` use ZIP;
`.tar` uses TAR; `.tgz` and `.tar.gz` use compressed TAR.
Archive contents are traversed recursively, including nested archives. Use
`--recursive` to descend into ordinary input directories.

TAR member paths must be unique after path normalization. A duplicate file or a file/directory conflict rejects the entire TAR before its members are processed. Repeated directory headers are allowed. To recover captures from an already indexed TAR with repeated file paths, give each occurrence a unique path and rebuild the affected index.

## Validate every WARC file in a WACZ

Validate all WARC members:

```shell
warc validate collection.wacz
```

This finds files ending in `.warc` or `.warc.gz` throughout the WACZ, including
its `archive/` directory. Add `--continue-on-error` to process the remaining
files after a failure:

```shell
warc validate --continue-on-error collection.wacz
```

With `--continue-on-error`, a file-specific failure allows the next input to run and the command still returns a nonzero exit status. A full disk or exhausted disk quota stops the run, including when `--force` is enabled. Output already written to stdout can contain earlier records from the interrupted input. Shared WARC writers stage files until the run finishes.

The command reports per-file results and totals. It validates the contained
WARC files, not the WACZ package's manifests, indexes, or signatures.

## Read WARCs with shared or split gzip members

A seekable compressed WARC stores each record in its own gzip member.
When records share a member or cross member boundaries, use
`--sequential-gzip` with `validate`, `ls`, `cat`, `convert warc` or `repair`.
Plain WARC files in the same input are still read normally. Start at the
beginning of each file. A nonzero `--offset` is incompatible with this mode.

```shell
warc validate --sequential-gzip input.warc.gz
warc ls --sequential-gzip --json --fields=VSa input.warc.gz
warc cat --sequential-gzip --compress input.warc.gz > output.warc.gz
```

The last command writes a separate gzip member per record. Use a new filename
and check the exit status before using the output. Redirection can leave a
partial file on failure. For managed output, use an existing empty directory.

```shell
warc convert warc --sequential-gzip --one-to-one --output-dir normalized/ input.warc.gz
```

Both workflows produce record-aligned gzip for indexing, audit, recovery,
deduplication and period rewrites. `cat` preserves the input version and
serializes the original headers and raw blocks. Conversion rebuilds records
with the configured writer version and supports rotation and hooks.
Use `repair` with an explicit output directory to also correct record defects.

For sequential gzip reads, `ls` fields `V` and `S` measure **uncompressed**
offsets and sizes including WARC framing. JSON uses `uncompressedOffset`
and `uncompressedSize`. These values cannot locate records in the gzip file.
Build fresh indexes against the recompressed files.

## Read damaged WARC files

When an embedded HTTP message cannot be parsed but its WARC block is complete,
`validate` reports a finding, continues scanning and exits nonzero. `convert warc`
and `dedup` preserve the bytes and issue a warning. Independent validation
errors still count. `repair` reports the defect even when it can write the block.

Use `cat` to copy a complete record. Requesting a decoded payload or protocol
header fails if that representation is unavailable. `ls` reads just the WARC
headers when the requested fields and filters allow it.

`--strict` stops at a parsing error. `--force` scans for the next signature
after unexpected boundary bytes and reports the skipped range. Neither flag
permits a short final record. All five commands stop when they reach
`--limit` or `--nth`. A limited scan can miss later errors, including a
damaged gzip trailer in the same member. Run `warc validate --sequential-gzip`
without selection limits to check the entire stream.

## Recover an incomplete final record

Use a fresh output directory and keep the original archive for comparison.

```shell
warc repair --incomplete-tail=salvage --output-dir repaired input.warc.gz
warc convert warc --incomplete-tail=drop --output-dir complete input.warc
warc convert arc --incomplete-tail=salvage --output-dir converted input.arc.gz
```

All three commands default to `--incomplete-tail=reject`. The other policies
require confirmed physical end of input.

| Final damage | `drop` | `salvage` |
| --- | --- | --- |
| Recognizable partial signature or header | Omit it | Fail without a usable header |
| Short block, including zero bytes | Omit the record | Keep the available bytes and correct the length |
| Complete block missing a delimiter or gzip trailer | Omit the record | Restore framing without adding a truncation header |

A shortened block keeps a valid `WARC-Truncated` reason or receives
`WARC-Truncated: unspecified`. Salvage preserves embedded HTTP bytes,
replaces the block digest with SHA-256 and removes stale payload digests.
It adds a payload digest only for an unsegmented resource whose payload is
the block. A lost gzip trailer leaves the original checksum unverified.

Salvage refuses revisits and segmented records. Neither policy accepts
checksum failures, arbitrary junk, a short member followed by more input,
or an unusable ARC file description. Plain ARC files can still omit the
last newline.

When recovery occurs, conversion and repair publish completed output, report
the action and exit nonzero. The same applies to a gap skipped with `--force`.
Recovered inputs receive no clean checkpoint. A fatal error prevents publication
of the affected output, including the entire shared output when writing
multiple inputs together.

## Select a file inside an archive

Use `--input-file` to select the archive and pass the member path as an argument:

```shell
warc validate --input-file collection.wacz archive/capture.warc.gz
warc cat --input-file collection.zip records/example.warc.gz
```

## Select a format explicitly

Use `zip://`, `tar://`, or `tgz://` when the archive has an unusual extension:

```shell
warc ls --input-file 'zip://my archive.data' --recursive /
warc ls --input-file 'tar:///var/data/collection.bin' --recursive /
warc ls --input-file 'tgz://compressed-backup.data' --recursive /
```

The prefix selects the format. Everything after `://` is a literal filename,
including `%`, `#`, `?`, `@`, and `:`. Absolute paths keep their leading
separator.

For example, these select different files:

```shell
warc ls --input-file 'zip://my archive.zip' --recursive /
warc ls --input-file 'zip://my%20archive.zip' --recursive /
```

The first filename contains a space; the second contains the literal characters
`%20`. No percent decoding occurs. Likewise, `zip://archive.zip#backup` opens
a file named `archive.zip#backup`; it does not discard `#backup`.

Plain archive filenames follow the same literal-path rule. Older versions
interpreted archive prefixes as URLs; replace percent-encoded spaces with actual
spaces when migrating those commands.

## Read from FTP

An FTP URL selects the server and credentials. Supply directories or filenames
as positional arguments:

```shell
warc ls --input-file 'ftp://user:password@example.org:2121' --recursive archives/2025
warc cat --input-file 'ftp://user:password@example.org' archives/example.warc.gz
```

The default port is 21. An empty URL path or a trailing `/` selects the account's
login directory; the slash does not change to the server's root directory.

This form is rejected:

```shell
warc ls --input-file 'ftp://user:password@example.org/archives/2025'
```

Move `archives/2025` to the command arguments instead. Queries and fragments,
including empty `?` and `#` components, are also rejected.

FTP credentials use URL escaping. For example, `user%40example` decodes to
`user@example`, and `p%23ss+word` decodes to `p#ss+word`. A literal `+` stays
a plus sign; credentials are decoded once.

## Temporary storage and archive size

Processing a ZIP/WACZ archive stored on FTP requires temporary disk space
for the downloaded archive:

```shell
warc ls --input-file 'ftp://user:password@example.org' archives/collection.zip
```

FTP ZIP/WACZ archives encountered during traversal are downloaded to the system
temporary directory before their entries
are processed, releasing the FTP connection for other inputs. The files are
removed during normal command cleanup.

Local ZIP/WACZ archives remain open until their queued member reads finish. TAR/TGZ archives
are loaded into memory before processing; their uncompressed contents must fit
in available memory. `--tmp-dir` does not move TAR/TGZ contents out of RAM.

## Original URIs and derived hostnames

Display the stored target URI alongside its derived hostname:

```shell
warc ls --fields ah example.warc
```

For a target URI such as `HTTP://Example.COM:80/path?q=+`, the URI field retains
that text while the hostname field displays `example.com`. Hostname extraction
uses WHATWG normalization; it does not rewrite the stored URI.

To stop on WARC validation errors:

```shell
warc validate --strict example.warc
```

Strict WARC validation is not a switch to reject every recoverable WHATWG URL
issue. URI validation preserves the original header text.
