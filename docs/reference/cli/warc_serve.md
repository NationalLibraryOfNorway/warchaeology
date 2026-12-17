---
title: "warc serve"
---
## warc serve

Serve a Badger index, zipnum cluster, WACZ, or standalone CDX index

```
warc serve [FILE/DIR...] [flags]
```

### Options

```
      --address string                          HTTP listen address (default ":9999")
      --allow-same-origin-replay[=true|false]   enable raw archived HTTP responses on the management origin
      --badger-database string                  Badger database name
      --close-input-file-hook string            command to run after closing each input file; the command receives these environment variables:
                                                    WARC_COMMAND contains the subcommand name
                                                    WARC_HOOK_TYPE contains the hook type (OpenInputFile, CloseInputFile, OpenOutputFile, CloseOutputFile)
                                                    WARC_FILE_NAME contains the file name of the input file
                                                    WARC_ERROR_COUNT contains the number of errors found if the file was validated and the validation failed
      --collections-dir string                  directory of independently writable collections
  -c, --concurrency int                         number of input files to process in parallel (default 21)
      --continue-on-error[=true|false]          continue processing remaining files and directories after errors
      --dir-root string                         export filenames relative to this directory
  -f, --force[=true|false]                      scan for the next WARC or gzip signature after unexpected boundary bytes
      --ftp-pool-size int32                     size of the FTP connection pool (default 1)
      --fulltext[=true|false]                   index available text extracts in embedded Bleve
      --fulltext-dir string                     Bleve index directory (default: fulltext subdirectory of the index database)
      --fulltext-rebuild[=true|false]           rebuild text search from registered captures
  -h, --help[=true|false]                       help for serve
      --id strings                              only process records with these record IDs; repeat the flag or use a comma-separated list
      --index-dir string                        Badger index database directory (default: warchaeology/warcdb in the user data directory)
      --index-format string                     badger or zipnum (default "badger")
      --index-tmp-dir string                    temporary sort directory
  -i, --input-file string                       input filesystem source; default is the local OS filesystem
                                                Legal values:
                                                    /path/to/archive.( tar | tar.gz | tgz | zip | wacz )
                                                    zip://LITERAL_PATH, tar://LITERAL_PATH, tgz://LITERAL_PATH (no URL decoding)
                                                    ftp://user:password@host:port (endpoint only; optional trailing /)
                                                FTP paths belong in command arguments; URL queries and fragments are not supported.

      --lax-host-parsing[=true|false]           allow lenient host parsing in URL parsing
      --lenient[=true|false]                    minimize validation for faster, more permissive parsing
  -l, --limit int                               maximum number of records to process; ignored when --nth is set
      --long-url-keys string                    persistent Badger ingestion of URL keys over 60000 bytes: preserve, skip, or error; file exports always preserve keys (default "preserve")
  -m, --mime-type strings                       only process records with these MIME types; repeat the flag or use a comma-separated list
  -n, --nth int                                 process only the n-th record after filtering
  -o, --offset int                              start processing at this byte offset in the input file (default: 0)
      --open-input-file-hook string             command to run before opening each input file; the command receives these environment variables:
                                                    WARC_COMMAND contains the subcommand name
                                                    WARC_HOOK_TYPE contains the hook type (OpenInputFile, CloseInputFile, OpenOutputFile, CloseOutputFile)
                                                    WARC_FILE_NAME contains the file name of the input file
      --path-prefix string                      prefix for all routes
      --playback-url-base string                playback collection URL for console replay links (e.g. https://replay.example.org/archive/)
      --post-append[=true|false]                include paired request method and body in capture keys
      --query-result-limit int                  maximum returned interactive captures (default 10000)
      --query-scan-limit int                    maximum captures examined by interactive queries (default 10000)
      --read-only[=true|false]                  reject ingestion and report mutations
  -t, --record-type strings                     only process records with these record types; repeat the flag or use a comma-separated list.
                                                Legal values:
                                                    warcinfo, request, response, metadata, revisit, resource, continuation and conversion
  -r, --recursive[=true|false]                  walk input directories recursively
  -S, --response-code string                    only process records by HTTP response code
                                                Example:
                                                    200    - only records with a 200 response
                                                    200-300    - records with response codes between 200 (inclusive) and 300 (exclusive)
                                                    500-    - response codes from 500 and above
                                                    -400    - all response codes below 400
      --skip-overflow-scans[=true|false]        use only inline Badger rows for prefix, host and domain CDX queries
      --sort[=true|false]                       sort and deduplicate text index output on stdout
      --source-file-list string                 path to a file listing input paths, one per line
      --strict[=true|false]                     fail on the first validation error
      --suffixes strings                        only process files with these suffixes (default [.warc,.warc.gz,.wacz])
  -s, --symlinks[=true|false]                   follow symbolic links while walking
      --tmp-dir string                          directory used for temporary files (default "/tmp")
      --upload-max-bytes int                    maximum decoded CDX upload bytes (default 134217728)
      --upload-max-line int                     maximum bytes per uploaded index row (default 1048576)
      --upload-timeout duration                 maximum upload duration (default 5m0s)
      --wacz-index string                       WACZ indexing: auto imports embedded indexes; warc scans contained WARCs; direct serves one embedded index read-only (default "auto")
      --warc-root string                        serve referenced WARC files beneath this directory with a standalone capture index
      --warcserver-prefix-max-records int       warcserver prefix result limit (default 1000)
      --zipnum-dir string                       immutable published zipnum cluster
```

### Options inherited from parent commands

```
      --config string       path to config file; if unset, searches standard XDG config locations and the current directory for config.yaml
  -O, --log-file string     log output destination ('-' for stderr) (default "-")
      --log-format string   log output format (text or json) (default "text")
      --log-level string    minimum log level (debug, info, warn, error) (default "info")
```

### SEE ALSO

* [warc](warc.md)     - A tool for handling warc files
