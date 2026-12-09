# Processing Parquet files

Build the CLI from this checkout with `go build -o ./pseudonom ./cmd/pseudonom`. Use one local Parquet file as the source and a separate Parquet file as the destination. The default destination has a separate `.sanitized.parquet` name. Review every suggested policy before writing customer data.

```sh
./pseudonom scan --path customers.parquet > customers.yaml
./pseudonom run -c customers.yaml --dry-run
./pseudonom run -c customers.yaml --output-path customers.sanitized.parquet
```

Set `PSEUDONOM_KEY` as for other sources to reuse a mapping key. The local UI also accepts Parquet. Its inspection and preview screens display original samples to the operator. Column names appear in configs, reports and scan diagnostics. Treat those artifacts as sensitive if identifiers occur in column names.

## Fields and mappings

The table planner aligns policies to leaf columns. Use a dotted path such as `contact.email` for a field inside a struct. The default unknown-column policy fails the run. The existing keep and drop policies also apply. Dropping every child removes the enclosing group. A collision between dotted paths fails inspection. The engine shares state across row groups and performs its usual learning pass for related names and identities.

| Field | Available operations |
| --- | --- |
| UTF-8 string | Existing text policies, including free_text for embedded values. JSON serialized in a string is processed as text. |
| Signed and unsigned integers | Integer-compatible results within the declared width. An out-of-range or nonnumeric result fails the entire write. |
| DATE and TIMESTAMP | Keep or apply date/date_of_birth. Timestamp precision and the Parquet UTC-adjustment flag come from the schema. Embedded Arrow schemas on timestamp inputs are refused because they can contain a named timezone that the Parquet type alone cannot reproduce. |
| Boolean, float, double, binary, fixed-length binary, decimal, time, UUID, enum and annotated JSON | Keep the original physical value and logical type, or drop the field. An incompatible transformation fails. |
| Optional leaf | The null policy can clear the value. Existing nulls and absent parent structs retain their definition levels. |

Supported compression is uncompressed, Snappy, GZIP and Zstandard. Dictionary-encoded input is decoded before transformation. Repeated fields, lists, maps, INT96 timestamps, external chunks, encrypted files and unsupported annotations are refused. A file can use a supported codec and still exceed a resource limit.

## Metadata and publication

The writer re-encodes transformed rows. It retains the Parquet root schema name, field names, field order, field identifiers and type annotations for included fields. It discards arbitrary file and column key/value metadata, including pandas and embedded Arrow schemas. Arrow extension objects are never reconstructed. Application-specific type information in that metadata is lost. Dictionary entries and auxiliary indexes are generated from output rows. The writer skips page statistics and bounds for included leaves. Input bloom filters, sorting declarations and original data pages are discarded. The file contents, compression ratio and row-group layout can change.

The destination directory must exist. Pseudonom creates a private temporary file there, closes the Parquet writer, syncs the file and checks its serialized footer against the writer metadata and verifies the row count, schema paths, chunk ranges and page layout. Publication uses a same-directory hard link for the default no-clobber policy and rename for explicit replacement. The destination filesystem must support the selected operation. Existing source aliases and output symlinks are refused. On Unix the destination directory is synced after publication. Other platforms depend on filesystem durability guarantees. Ordinary failures remove the temporary file. A process kill or power loss can leave a private `.pseudonom-parquet-*` file containing the partially transformed output. Handle it as sensitive data.

## Limits and isolation

| Resource | Limit |
| --- | --- |
| Source and output | 4 GiB each. Lower with PSEUDONOM_PARQUET_MAX_FILE_BYTES. |
| Footer / page header | 4 MiB / 1 MiB |
| Schema / depth | 257 elements including root / 16 levels including root |
| Row groups / pages | 4,096 / 65,536 per file |
| Rows | 10,000,000. Lower with PSEUDONOM_PARQUET_MAX_ROWS (positive decimal integer). |
| Declared uncompressed column chunk / row group | 128 MiB / 512 MiB |
| Compressed or uncompressed input page | 16 MiB by default. Set PSEUDONOM_PARQUET_MAX_PAGE_BYTES between 1 and 67,108,864 bytes. |
| Values per page / entries per dictionary | 1,048,576 |
| Variable-width input value / decoded row | 8 MiB / 16 MiB. Lower the value limit with PSEUDONOM_PARQUET_MAX_VALUE_BYTES. |
| Inspection samples | At most 16 MiB of counted cell payloads |
| Output buffering | Start at 2,048 rows per group and raise the row target for large row/column counts. Flush after about 8 MiB of accumulated cell payloads. |

The footer, group-count and page-count limits govern external input. Private output uses structural checks against its own writer metadata. A very wide generated file may require a reader with higher admission limits for a subsequent run. All environment limits use positive decimal integers. These checks apply to format structures. Library scratch memory, Go heap overhead and engine mapping state add to RSS. The number of distinct identities affects memory use. Parser calls execute in-process, and an OS kill can interrupt cleanup. Use the CLI in an isolated process or container for hostile input. Mount a stable, read-only input, expose a private destination directory, disable networking and impose memory, CPU, disk and wall-clock limits. Protect the directory components from concurrent modification. On Linux a cgroup can impose a hard memory limit, and `timeout --signal=INT --kill-after=5s 10m` can bound wall time. Use equivalent OS or VM controls on other platforms. The parser has no remote key provider and accepts only local file handles. Input validation and panic handling cannot contain a runtime fatal error.

## Measured local runs

The table records individual CLI runs on a shared Linux VM during development, including transformation and final publication. Samples were the first 500 records, re-encoded locally in groups of 100. Measurements used scan-generated policies, process wall time and maximum RSS. CPU is aggregate process CPU time divided by wall time. I/O sizes are bytes. Temporary output grew to the final output size before publication.

| Input | Rows | Input bytes | Output bytes | Seconds | Rows/s | Peak RSS (KiB) | CPU |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Structured PII, sample | 500 | 618,956 | 322,795 | 0.509 | 982 | 67,208 | 93% |
| Structured PII, full file | 225,000 | 100,294,040 | 115,430,560 | 158.484 | 1,420 | 433,804 | 86% |
| Privasis-USA, sample | 500 | 6,093,063 | 4,947,991 | 10.173 | 49 | 117,748 | 89% |
| Privasis-USA, full file | 26,725 | 170,482,507 | 154,808,435 | 458.728 | 58 | 351,480 | 88% |

The original 26,725-row Privasis file exceeded the default page limit. The full run used PSEUDONOM_PARQUET_MAX_PAGE_BYTES=67108864 with a 3 GiB process address-space limit and a 900-second wall deadline. PyArrow 26.0.1 independently read both full outputs and both samples. Field schemas matched, and kept columns in both samples compared equal.

**Text detection needs policy review.** Across the full Privasis file, 106,267 distinct-per-document annotated PII strings (keys in the annotation mapping) of at least three characters occurred verbatim in the original text. Of those, 100,080 (94.2%) still appeared verbatim in the corresponding output text. There were eligible matches in 25,334 documents. The 500-document sample yielded 1,808 survivors among 1,951 matches. The existing free_text policy recognizes patterns such as emails, URLs, IP addresses, card numbers and US phone numbers. Name replacement depends on names known to the engine. Other names, places, organizations and identifiers in prose can survive. This exact-substring test measures residual content for the generated configuration. It does not establish overall detection accuracy. Completing a transformation does not establish anonymity.

The independent review also measured an 8.5-million-row, single-integer scramble at 149.9 seconds and 53 MiB peak RSS. A one-million-row, 100-column run with one scrambled field took 48.6 seconds and 183 MiB peak RSS. Transform choice and column width both affect throughput.

## Dependency and review

Build with Go 1.27.4 or later. The implementation uses Apache-2.0-licensed parquet-go v0.33.1 through its low-level row API. The Go implementation fits the existing binary distribution. The reader uses local handles and explicit codec limits. Upstream supports its latest release only. Updates require repeating schema, privacy, resource and malformed-input tests. See the [upstream module](https://pkg.go.dev/github.com/parquet-go/parquet-go@v0.33.1) and its [security policy](https://github.com/parquet-go/parquet-go/security/policy).


Run the optional independent interoperability check with a built binary and a Python environment containing PyArrow. It generates its own temporary fixture covering decimal scale, unsigned integers, fixed-length binary, dates, UTC timestamps, time of day, nulls and repeated identities.

```sh
python scripts/parquet-roundtrip.py ./pseudonom
```
