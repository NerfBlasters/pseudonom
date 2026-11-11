# pseudonom

Turn production data into data you can safely hand to developers, test
suites and AI tools, without losing the properties that make production data
useful for finding bugs.

pseudonom replaces personal data with realistic stand-ins that keep the
original's **shape** and **relationships**:

| Original | Sanitized |
| --- | --- |
| `Alice` `Johnson` | `Trish` `Pedroza` |
| `Bob` `Johnson` | `Joe` `Pedroza` (the shared surname is still shared) |
| `alice.johnson@northwind-traders.example` | `trish.pedroza@keencrane-safearc.example` |
| `bjohnson@gmail.com` | `jpedroza@gmail.com` (initial + surname of the new name) |
| `(312) 555-0142` | `(312) 811-3156` |
| `1420 W. Maple Ave Apt 3B` | `8312 W. Smith Ave Apt 1V` |
| `Springfield`, `IL`, `62704` | `Wonder Lake`, `IL`, `60097` (a real IL city and one of its real ZIP codes) |
| `4111 1111 1111 1111` | `4111 1156 2359 9655` (same issuer, still passes the Luhn check) |
| `María O'Brien-Smith` | same length, accent, apostrophe and hyphen |

It reads CSV, JSON / JSON Lines, SQLite, PostgreSQL, MySQL / MariaDB and SQL
Server. It is one static binary with no runtime dependencies.

## How it is used

1. **Configure in a browser.** `pseudonom ui` opens a local web page. Pick the
   source, pick tables, look at each column with sample rows, and choose a
   pattern per column. pseudonom suggests patterns for columns that look like
   personal data; a live preview shows the result.
2. **Export the config.** The page produces a `pseudonom.yaml` that describes
   what to do to which column. It contains no hosts or credentials.
3. **Run it anywhere.** `pseudonom run -c pseudonom.yaml` applies the config
   non-interactively. In a pipeline, connections and the key come from
   environment variables.

```bash
go install github.com/NerfBlasters/pseudonom/cmd/pseudonom@latest

pseudonom ui                                   # configure, preview, export
pseudonom run -c pseudonom.yaml                # apply
pseudonom scan --path customers.csv > pseudonom.yaml   # or: a suggested config without the GUI
```

Try it on the fabricated example data in this repository:

```bash
PSEUDONOM_KEY=$(pseudonom keygen) pseudonom run -c examples/pseudonom.yaml
```

## What is preserved

- **Consistency.** With the same key, the same input always becomes the same
  output, in every column, table, file and run. Foreign keys and joins on
  sanitized columns still work.
- **Uniqueness.** Different emails, usernames, names, phone numbers and
  identifiers never collapse into one, so unique constraints still hold.
- **Shared parts.** A first name and a surname are each mapped on their own.
  Two customers who share a surname share the replacement surname.
- **Derived values.** An email or login built from a person's name
  (`jsmith`, `john.smith`, `smithj84`) is rebuilt the same way from the
  replacement name. Tables with name columns are read first, so the same
  address in a table that has no name beside it gets the same replacement.
- **Length, case and punctuation.** Replacements have the same number of
  characters, the same UPPER / lower / Title casing, and every space, hyphen,
  apostrophe and bracket where it was. Fixed-width columns keep fitting.
- **Validity.** City, state and ZIP still agree. Card numbers keep their
  issuer prefix and Luhn validity. SSNs are structurally valid. UUIDs keep
  their version. Private IP addresses stay in their private range.
- **Time.** All dates in a row move by the same number of days, so intervals
  and ordering survive. Dates of birth keep their year. Formats are kept.
- **NULLs and blanks** stay NULL and blank.

## Patterns

Run `pseudonom patterns` for the full list with options.

| Category | Patterns |
| --- | --- |
| People | `given_name`, `family_name`, `full_name`, `email`, `username`, `company`, `date_of_birth` |
| Contact and address | `phone`, `street_address`, `city`, `state`, `postal_code`, `full_address` |
| Identifiers | `ssn`, `credit_card`, `uuid`, `scramble`, `token` |
| Network | `ip_address`, `mac_address`, `hostname`, `url` |
| Values | `date`, `numeric_noise`, `free_text` |
| Basic | `keep`, `mask`, `fixed`, `null` |

`scramble` is the general-purpose one: letters become letters of the same
case, digits become digits, everything else stays. Use it for account
numbers, licence plates, policy numbers and the like.

Columns in one row find each other by role: `email` uses the row's name
columns, `postal_code` uses its `city` and `state` columns. When a row
describes two people or two addresses, give the related columns the same
`group` (for example `billing` and `shipping`). In JSON, values are matched
with their nearest neighbours in the document, so each element of an
`addresses` array is handled on its own.

## The config file

```yaml
version: 1
source:
  type: postgres            # csv, json, jsonl, sqlite, mysql, postgres, mssql
output:
  type: sqlite
  path: sanitized.sqlite
  if_exists: fail           # fail (default), replace, append
options:
  on_unknown_column: fail   # fail (default), drop, keep
tables:
  - name: customers
    columns:
      - {name: id, pattern: keep}
      - {name: first_name, pattern: given_name}
      - {name: last_name, pattern: family_name}
      - {name: email, pattern: email}
      - {name: ship_city, pattern: city, group: shipping}
      - {name: ship_state, pattern: state, group: shipping}
      - {name: ship_zip, pattern: postal_code, group: shipping}
```

Every column is listed, including the ones that are kept. That is deliberate:
with `on_unknown_column: fail`, a pipeline run stops when production has
gained a column the config has never seen, instead of copying a new field of
personal data into the sanitized output unreviewed.

Tables that are not listed are not read and not written.

## Connections, credentials and the key

The config has no field for a host, user, password or connection string, and
rejects a file that contains one. They come from the environment:

| Variable | Meaning |
| --- | --- |
| `PSEUDONOM_KEY` | Secret key, at least 16 characters. `pseudonom keygen` makes one. |
| `PSEUDONOM_SOURCE_DSN` | `postgres://user:pass@host:5432/db`, `mysql://user:pass@host:3306/db`, `sqlserver://user:pass@host:1433?database=db` |
| `PSEUDONOM_SOURCE_HOST`, `_PORT`, `_USER`, `_PASSWORD`, `_DATABASE`, `_PARAMS` | The same, as separate values |
| `PSEUDONOM_OUTPUT_...` | The same set, for a database output |
| `PSEUDONOM_SOURCE_PATH`, `PSEUDONOM_OUTPUT_PATH` | Override the file paths in the config |

`env:` on an endpoint changes the prefix, and `options.key_env` the key's
variable name, if your pipeline already uses other names.

**The key.** The key decides the replacements. Keep it in your secret store:

- The same key reproduces the same output, which keeps test fixtures stable
  and lets separately sanitized tables still join.
- Someone holding the key *and* a candidate original value can check whether
  it maps to a given output. Treat it like a credential, and use a different
  key for each audience you would not want comparing notes.
- Without `PSEUDONOM_KEY`, a run uses a random key and says so. The output is
  consistent within that run only.

### In a pipeline

```yaml
# GitHub Actions
- run: pseudonom run -c pseudonom.yaml --report pseudonom-report.json
  env:
    PSEUDONOM_KEY: ${{ secrets.PSEUDONOM_KEY }}
    PSEUDONOM_SOURCE_DSN: ${{ secrets.PROD_REPLICA_DSN }}
    PSEUDONOM_OUTPUT_DSN: ${{ secrets.DEV_DB_DSN }}
```

For the clone, sanitize, promote pattern, see
[Sanitizing a database in place](#sanitizing-a-database-in-place).

`run` exits non-zero on any error. `--dry-run` reads and transforms
everything and writes nothing. `--report` writes per-column counts of values
replaced, left unchanged and empty.

## Sanitizing a database in place

Copy mode writes sanitized rows somewhere new. In-place mode instead rewrites
a database where it is, which keeps everything a copy cannot carry over:
constraints, indexes, views, triggers, sequences and grants.

It is meant for a disposable clone, never for production itself:

1. Clone production to a staging database (restore a backup, or your
   platform's clone or branch feature).
2. Sanitize the clone in place.
3. Promote the clone to the dev environment (rename it, repoint dev at it, or
   dump and restore it).

```yaml
version: 1
mode: in_place
target:
  type: postgres            # sqlite, mysql, postgres, mssql
tables:
  - name: customers
    columns:
      - {name: id, pattern: keep}
      - {name: email, pattern: email}
  - name: audit_log
    truncate: true          # delete every row instead of rewriting them
  - name: products
    columns:
      - {name: sku, pattern: keep}
      - {name: title, pattern: keep}
```

```bash
PSEUDONOM_TARGET_DSN=postgres://user:pass@staging-host:5432/app_staging \
  pseudonom run -c pseudonom.yaml --confirm-database app_staging
```

`pseudonom scan --type postgres --in-place` writes a starting config, and the
web UI offers "This database, in place" as an output.

Because this destroys the original values, the mode is fenced in:

- **Its own connection variables.** It reads `PSEUDONOM_TARGET_*` only. A
  `PSEUDONOM_SOURCE_DSN` that points at production is never used.
- **You name the database.** `--confirm-database` (or
  `PSEUDONOM_CONFIRM_DATABASE`) must match the name the server reports for
  the connection, or nothing is touched. Two servers can hold databases with
  the same name, so this does not replace pointing the variable at the right
  host.
- **Every table is accounted for.** An unlisted table would stay exactly as
  it was, so the run stops if the database has one. List it with all columns
  `keep`, or `truncate: true`, or set `options.on_unknown_table: keep`.
- **One run per clone.** A small `pseudonom_state` table records the run.
  A second run, or a run after one that failed part-way, is refused: it
  would replace replacements and break the consistency between tables.
  Start again from a fresh clone. (`--force` overrides this.)
- **Everything is checked first.** The config is validated against the whole
  database before the first row is changed, and `--dry-run` changes nothing.

Limits of in-place mode:

- Each rewritten table needs a **primary key** (SQLite's implicit rowid
  counts). Tables without one can be truncated, or sanitized in copy mode.
- **Primary key columns cannot be changed.** Rows are located by them and
  other tables point at them. If a key is itself personal data (an email as
  primary key), use copy mode for that table.
- A changed column that **other tables reference by foreign key** needs
  `ON UPDATE CASCADE`, or the database will reject the update.
- A **unique column whose values are densely packed** (every number from
  0000 to 9999 in use) can fail: one row's new value may equal another row's
  not-yet-replaced value. Emails, names and similar sparse values are fine.
- It is **not atomic across the database**. Rows are committed in batches;
  a failure leaves the clone partly sanitized and the marker says so.
- Old values can linger in **backups, write-ahead logs, replicas and free
  pages**. Promote the clone by dump and restore if that matters to you.
- Triggers on the tables fire for these updates.

## Outputs

The source is opened read-only and never modified. pseudonom refuses to write
over the source file, and refuses to overwrite existing output unless
`if_exists` says so.

| Output | Behaviour |
| --- | --- |
| `csv`, `json`, `jsonl` | One file, or a directory with one file per table. A CSV source's delimiter, line endings and BOM are kept. |
| `sqlite` | Creates the file and tables. From a SQLite source, tables and indexes are recreated from the original definitions. |
| `postgres`, `mysql`, `mssql` | Inserts into tables that **already exist**: create the schema first, with your migrations. List tables in an order that satisfies foreign keys. |

A JSON source is a document tree and can be written as `json` or `jsonl`.

## The web UI and security

`pseudonom ui` listens on `127.0.0.1` only. The URL it prints contains a
random token that every request must carry, and requests addressed to any
other hostname are refused, so other sites open in your browser cannot reach
it. Database details typed into the page are held in memory until you stop
the program; they are not written to disk or into the exported config.

## Limits worth knowing

- **Suggestions are not a guarantee.** Auto-detection uses column names and a
  sample of values. Review every column. A column left at `keep` is copied
  as-is.
- **Free text is best effort.** `free_text` finds emails, URLs, IPs, SSNs,
  card and phone numbers, and the names in the same row's name columns. It
  does not find other people's names or addresses written in prose. Use
  `null` or `mask` for text you cannot risk.
- **Addresses are US-aware.** City and ZIP replacement uses US data. Other
  countries' cities and postal codes keep their length and format but become
  made-up words and codes.
- **State is kept**, and so are a phone number's area code, a card's issuer
  prefix, a date of birth's year and public mail domains such as `gmail.com`.
  These keep the data realistic; combined with other kept columns they can
  narrow down who a row is about. Pseudonymized data is lower-risk, not
  anonymous: keep treating it as confidential.
- **Not copied** in copy mode: views, triggers, sequences' current values,
  and (outside SQLite to SQLite) constraints and indexes. In-place mode
  keeps all of them.
- **Memory** grows with the number of distinct names, emails and similar
  values, because uniqueness is tracked for the whole run. This has not been
  measured on very large databases yet.
- **JSON keys containing `.`** or ending in `[]` cannot be addressed.

## Development

```bash
go test ./...             # unit and end-to-end tests on files and SQLite
scripts/integration.sh    # PostgreSQL, MariaDB and SQL Server in Docker
```

Everything in `examples/` and in the tests is fabricated. Do not add real
data, real hostnames or credentials to this repository.

Embedded name and postal data are credited in [NOTICE.md](NOTICE.md). The
code is under the [MIT licence](LICENSE).
