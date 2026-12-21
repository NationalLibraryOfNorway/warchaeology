---
title: Audit and recover a deduplicated collection
---

A revisit can replay only if its donor supplies the right payload. Start by preserving the surviving WARCs, originals, backups, old CDX indexes, and any pre-loss file manifests. Audit a stable collection while writers are stopped or use a read-only snapshot.

## Find the impact of lost files

```sh
warc audit surviving/ --concurrency 4 --report impact.json
warc audit surviving/ --verify-payloads --report payloads.json
warc audit surviving/ --originals original-crawls/ --report comparison.json
```

Give the command the whole local collection root. It descends through subdirectories and reads regular `.warc` and `.warc.gz` files. Include older files that may contain donors. Reports use new paths outside the inputs. Omitting `--report` writes JSON to standard output.

By default, audit scans WARC headers concurrently and writes a compact temporary Badger inventory. Each WARC is read once. Gzip members are decompressed and their trailers checked. After all scans finish, audit follows the references using record IDs. It builds a URI and date lookup only when needed. A donor can appear in the last file scanned. Set `--concurrency` to tune file parallelism. The default is four workers or the Go CPU limit, whichever is lower.

The default report has `summary.mode: "references"`. The records array contains problems with their file, physical byte offset, record ID, and available reference evidence. Successful references count toward `reference-resolved`. Records with the same ID and the same reference metadata are treated as equivalent in this mode.

Use [`--verify-payloads`](#verify-payloads) to check whether the surviving donor supplies the bytes declared by each revisit.

Check `summary.scanComplete` and `filesExamined` first. An unreadable file makes coverage incomplete while other files are still examined. A nonzero exit means findings or an execution error require attention.

| Report result | What it establishes |
| --- | --- |
| `distinctMissingTargets` | Number of distinct unresolved reference identities. Multiple identities can belong to the same lost file. |
| `directly-dangling` | The immediate target is absent from this inventory. |
| `transitively-dangling` | An intermediate revisit exists, but a later link is missing. The target field identifies that missing link. |
| `digest-mismatch` or `invalid-record` | A resolved chain contains contradictory digest or record evidence. |
| `unverifiable` or `conflicting-id` | The detail explains the limitation, such as conflicting copies, a cycle, an unsupported profile, or a segmented dependency. |
| `reference-resolved` | The recorded reference chain resolves using WARC headers. |
| `output-consistent` | The chain resolves and its declared payload digests match the surviving donor bytes. |
| `original-verified` or `original-mismatch` | An original full capture with the same ID, URI, and date supplied independent payload and protocol-header evidence. |
| `pre-existing-revisit` | The matched input was already a revisit. Its retained bytes cannot establish the original response body. |

The audit supports WARC 1.0 and 1.1 identical-payload profiles and follows up to 32 records. It resolves explicit IDs first. References without IDs require the exact original URI and instant. Unsupported profiles, including server-not-modified, remain findings. Compare the missing IDs, URIs and dates with your pre-loss inventory to identify lost files. A surviving collection cannot enumerate captures from a missing file that no surviving record references.

## Verify payloads

`warc audit COLLECTION --verify-payloads` reads and parses the WARC record blocks. It checks `WARC-Block-Digest` where present and fingerprints each record's WARC version, headers, and raw block to distinguish conflicting copies of the same record ID. It computes MD5, SHA-1, SHA-256, and SHA-512 over full response and resource payloads. For HTTP, the payload excludes protocol headers and transfer framing. Content encodings such as gzip are preserved.

For each resolved revisit chain, audit checks the declared payload digest of every revisit against the terminal donor's computed digests. It decodes hexadecimal, Base32, and standard Base64 labels before comparing digest bytes. It also checks the revisit's retained framing and compares any expected payload length with the donor's payload length. For a reference identified only by URI and date, matching digest evidence can select a donor when several candidates exist at that exact URI and instant. A tie that the evidence cannot resolve is reported as `unverifiable`.

The full report includes a row for each successfully verified revisit. These findings help distinguish the kinds of failure:

| Finding | Meaning |
| --- | --- |
| `output-consistent` | The reference chain resolves and the revisit labels match the surviving donor's computed payload digests. |
| `digest-mismatch` | A revisit declares a digest that disagrees with the donor's measured payload. |
| `invalid-record` | A record has contradictory evidence, such as a wrong block digest or a full donor's payload digest disagreeing with its bytes. Malformed embedded HTTP also produces this finding. |
| `unverifiable` | Audit could not establish consistency. Examples include a missing or unsupported revisit digest, an incompatible payload length, or a donor with malformed embedded HTTP. |
| `legacy-chunked-digest` | The label matches the stored HTTP body with chunk framing included. See [Recover historical chunked payload digests](#recover-historical-chunked-payload-digests). |

`output-consistent` establishes consistency within the supplied collection. To check whether a revisit preserved the capture's original payload and protocol headers, supply `--originals DIR`. This enables full verification automatically. Audit finds the original by record ID and checks the URI and capture time. For an otherwise consistent revisit with a verifiable full original, it compares the original's payload SHA-256 with the donor's and compares the original's protocol headers with the revisit's. If the original ID is absent, the surviving collection's result stands.

Full verification scans files serially and uses a larger temporary Badger inventory for fingerprints, digest evidence, and report rows. `--concurrency` applies to the default reference scan. Full verification can spend substantially more CPU time and scratch space on large collections.

## Assess historical deduplication

Tests against historical main revision `4486911` reproduced two incorrect revisits. One used a valid HTTP block digest as a donor key for a different capture whose payload contained that entire HTTP message. That run exited successfully. Another capture declared a stale payload digest for different bytes. The run reported an error and still wrote a revisit. Local main revision `7703b9b` contains the same digest selection logic.

These examples establish the mechanism. The incidence in a collection depends on its inputs. An accurate payload digest on two identical bodies is the ordinary deduplication case. Loss of a donor file can break an originally correct revisit. Measure dangling references across the full surviving collection. To estimate wrong-body incidence, compare with original captures, stratify by producer and run, record the numerator and denominator, and report the coverage of digest-error runs separately. A sample drawn only from known failures cannot estimate the collection-wide rate.

Dedup copies readable records with unparsed embedded HTTP in full, preserving their block bytes and existing digest labels. These records are ineligible as donors or revisits, including with `--add-missing-digests`. A preserved malformed block alone produces a warning and a successful exit. An independent digest mismatch still produces a finding.

With `--force`, dedup reports the skipped byte range and rejects the affected output. Repair the input into a separate directory and verify the result before retrying. An incomplete final record also stops dedup.

Current dedup requires verified payloads and matching record types and digest labels. HTTP block-only responses stay full. Resources with only a block digest stay full unless you request missing digest generation. Use `--add-missing-digests` to calculate absent labels during deduplication. Existing labels remain evidence during donor checks. If you have established that the stored bytes are authoritative and a declared digest is wrong, run `warc repair` into a separate directory, validate that output, then deduplicate it. Correcting the label can make a formerly ineligible capture a donor or a revisit. A record with contradictory digest evidence stays full. Keep fresh donor and processed-file indexes together with their corresponding output when rebuilding.

## Hand off deduplicated output after success

Treat all output from a dedup run as provisional until the command exits successfully. In one-to-one mode, a completed WARC can contain a revisit to a donor that another worker is still writing. Use an isolated output destination for each run. If hooks copy or upload WARCs as files finish, keep those copies private until the run succeeds.

If a run fails or is interrupted, discard its output, any copies made by hooks, and its donor and processed-file indexes. Rerun with fresh output and index directories. `--continue-on-error` lets processing continue after errors while the run still reports failure. Retained indexes from successful runs can be used with the corresponding successful output.

## Recover into a fresh directory

```sh
warc recover surviving/ --output-dir recovered/ --recovery-source backup-a/ \
  --recovery-source backup-b/ --originals original-crawls/ --report recovery.json
```

Supply whichever evidence you have. A verified original can replace a bad revisit with the original full capture. When that original's block digest verifies but its payload header contradicts its bytes, recovery records the correction and writes the calculated SHA-256 payload digest. An exact backup donor with verified payload can restore many revisit references at once. A backup with a different digest label can require materializing a verified body with the revisit's own headers for local-CDX pywb replay. With `--verify-payloads`, a matching digest on an unrelated capture is reported as a candidate for investigation. Recovery requires exact reference or original-capture identity before using a record for a repair.

By default, recovery scans WARC headers and checks the bytes of donors and originals as it resolves revisits. It reuses donor evidence across revisits. Use `--concurrency` to tune the header scans. The default is four workers or the Go CPU limit, whichever is lower. Use `--verify-payloads` to check payloads across the collection, including unreferenced records, and to repeat full payload checks on the staged output.

Recovery copies surviving WARCs into a sibling staging directory, retaining relative paths and copying unaffected byte ranges even within repaired files. Supply a fresh destination outside all inputs. The JSON report records restorations and changed offsets. Recovery checks the framing and references of the staged collection, verifies the changed and restored records, and checks revisit payloads when a repair affects their chain. Inspect `summary.afterRecovery` for the resulting counts. A partial result stays in the reported `.incomplete-` directory and exits nonzero. With incomplete input coverage the command reports the issue before staging.

Rebuild CDX, capture databases, and other offset-based indexes from the published WARCs before switching replay. Test a recovered capture's date, response headers, and body with the backups disconnected. Retain the originals, manifests, and audit reports as evidence.

## Example: restore the response behind a revisit

Suppose a June response stored a page body in `june.warc.gz`. A July revisit in `surviving/july.warc.gz` retained its own HTTP headers and references the June record ID. The June file is now available only in `backups/`.

```sh
warc audit surviving/ --report july-impact.json
warc recover surviving/ --output-dir restored/ --recovery-source backups/ --report july-recovery.json
warc audit restored/ --report july-check.json
warc index --recursive --index-file restored.cdxj restored/
```

The first audit exits nonzero and names the missing June ID in a `directly-dangling` finding. Recovery checks the backup donor against the revisit, stages the records together, and verifies the result before publication. Confirm the successful exit and inspect `summary.afterRecovery`. The final audit can resolve July using the restored collection alone. Point replay at the new CDXJ and WARCs so its offsets refer to the published files.

## Recover historical chunked payload digests

Some older writers included HTTP chunk framing in the payload digest. For example,
a response storing the entity `hello` in one chunk could have a digest covering
the chunk size, delimiters, and terminator as well as those five bytes. Gowarc v6
computes the payload digest over the five entity bytes.

For a standalone full capture, `warc repair --only=legacy-chunked-digest`
corrects verified historical labels and preserves unrelated mismatches.
Unresolved mismatches give exit status 1.
See the [migration workflow](upgrading.md#migrate-historical-chunked-digests). For deduplicated WARCs, supply the directory
containing the full donor and its revisits together:

```sh
warc recover surviving/ --output-dir recovered/ --verify-payloads --report recovery.json
```

A `legacy-chunked-digest` finding means the old label matched the stored HTTP
body including its framing. Recovery checks the donor, follows the references,
and writes matching entity digest labels to the affected records. The report
records each correction as `corrected-legacy-chunked-digest`. Recovery also
handles revisits whose donor already has the corrected digest. Use
`--verify-payloads` to discover and correct legacy labels on unreferenced full
records as well. After verified
publication, rebuild the replay indexes against the recovered files.
