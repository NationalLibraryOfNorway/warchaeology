---
title: Contributing
---

## Build

Use Go 1.27 or later. CI uses Go 1.27.3.

```shell
go build -o warc
```

## Package boundaries

Keep shared flag parsing, configuration and command setup in `cmd/internal`.
For example, `cmd/internal/flag` parses `--incomplete-tail`, and
`cmd/internal/warccommand` turns command settings into options for the
conversion runner. Helpers specific to one command family can live under
that family's own `internal` directory.

Keep reusable processing in the repository's root `internal` directory.
`internal/conversion` runs file processing, tail recovery, publication and
checkpointing. `internal/warc` handles individual records. Pass settings into
these packages as Go values so they remain independent of command packages,
Cobra, pflag and Viper.

## Run tests

Use the ordinary suite for development and push checks.

```shell
go test ./...
go test -race ./...
```

Ordinary tests use real on-disk Badger databases. Even a one-record fixture can
map more than 2 GiB with Badger's defaults. In ordinary test binaries,
`internal/badgeropts.DefaultOptions` sets the memtable and value log to 16 MiB
each, so their initial mappings total about 64 MiB. These are logical file
sizes. Physical disk and memory usage vary by platform. Store-specific sizes
still take precedence. Normal CLI builds always use production settings.

Use `badgeropts.DefaultOptions` for new stores and apply any explicit settings
afterwards. Keep functional tests in the ordinary suite. Put tests that require
production-sized mappings or multi-GiB files in `*_largefiles_test.go` with
`//go:build largefiles` and names starting with `TestLargeFiles`. Keep shared
helpers available to both suites.

### Verify production-sized mappings

The `largefiles` tag runs the entire suite with production storage settings
and enables the dedicated large-file tests. Allow several GiB of free space
for temporary files. Run packages serially to reduce peak usage.

```shell
go test -tags=largefiles -p 1 -count=1 -timeout 10m ./...
```

Add `-run '^TestLargeFiles'` before `./...` to run only the dedicated tests.

The **Large-file tests** workflow runs on Linux each Sunday at 03:00 UTC.
It stays outside push and pull request checks. Before a release, use
**Actions → Large-file tests → Run workflow**, select the candidate branch
or tag and choose Linux, Windows or macOS. Include Windows when verifying
changes to file mapping or cleanup. Check the test and lint results before
publishing. The workflow itself only tests and lints the selected revision.

## Generate release artifacts locally

```shell
goreleaser release --clean --snapshot
```

Distribution builds explicitly strip debug information and symbol tables with
`-s -w`. Normal development builds retain debugging information. To build a
stripped binary directly:

```shell
CGO_ENABLED=0 go build -ldflags="-s -w" -o warc
```

## Generate CLI docs

```shell
go generate ./docs
```

## Run docs site locally

```shell
cd website
npm install
npm run start
```

## Breaking changes in release notes

GitHub's **Generate release notes** categorizes merged pull requests using
`.github/release.yml`. Apply the `breaking-change` or `Semver-Major` label to
a pull request containing a breaking change; both labels select the existing
**Breaking Changes** category.

Use a descriptive PR title and include migration instructions in its body.
Commit subjects containing `!` and `BREAKING CHANGE:` footers document intent,
but GitHub's built-in release-note generator does not use them to classify PRs.
Review the generated release and add the migration details from
[Migration notes](guides/upgrading.md) before publishing.
