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

It reads and writes Parquet, CSV, JSON / JSON Lines, SQLite, PostgreSQL, MySQL / MariaDB
and SQL Server, in any combination: the output need not be the same format as
the source. It is one static binary with no runtime dependencies.

See [Processing Parquet files](docs/parquet.md) for supported schemas, resource limits, privacy measurements and isolation requirements.

## How it is used

1. **Configure in a browser.** `pseudonom ui` opens a local web page. Pick the
   source, pick tables, look at each column with sample rows, and choose a
   pattern per column. pseudonom suggests patterns for columns that look like
   personal data; a live preview shows the result. A **sample run** puts the
   first rows of every table through the whole config and shows them before
   and after, without writing anything.
2. **Export the config.** The page produces a `pseudonom.yaml` that describes
   what to do to which column. It contains no hosts or credentials.
3. **Run it anywhere.** `pseudonom run -c pseudonom.yaml` applies the config
   non-interactively. In a pipeline, connections and the key come from
   environment variables.

```bash
go install ./cmd/pseudonom

pseudonom ui                                   # configure, preview, export
pseudonom run -c pseudonom.yaml                # apply
pseudonom scan --path customers.csv > pseudonom.yaml   # or: a suggested config without the GUI
```

The command above builds from a checkout. For a release, use the exact tag
from the [release page](https://github.com/NerfBlasters/pseudonom/releases)
in the install command. For example, once `v0.1.0` is published:

```bash
go install github.com/NerfBlasters/pseudonom/cmd/pseudonom@v0.1.0
pseudonom version
```

[Release preparation and binary verification](docs/releases.md) · [Security reporting](SECURITY.md)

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
- **Accented characters.** A name, company, street or place written with
  accented Latin letters keeps exactly those characters: `María` might become
  `Emíka`, `Gonçalves` `Wençworth`. The accented letter lands on its plain
  form if the replacement has one, otherwise on the nearest vowel (for a
  vowel) or consonant, so a replacement can stop being a dictionary word.
  The same name with and without its accent gets the same replacement apart
  from the accent, unless that spelling is already taken or would rebuild
  the original, in which case another word is used. A name made up entirely
  of accented letters loses them, since nothing else can be made of them. Other scripts (Cyrillic, Greek, CJK and so on) are
  replaced character by character within the same script.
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
| Values | `date`, `numeric_noise`, `free_text`, `entities` |
| Basic | `keep`, `mask`, `fixed`, `null` |

`free_text` handles prose. On its own it finds emails, URLs, IPs, SSNs,
card numbers, US-style phone numbers and the names in the row's own name
columns. Three options widen it: `dates: "true"` shifts dates written in the
text together with the row's date columns, `international_phones: "true"`
replaces numbers written with a `+` country code, and `ids: "true"` scrambles
ID-like tokens (six or more characters with at least four digits; this also
catches some amounts and codes). The options are off by default so existing
configs keep their output.

When the data already lists what is sensitive in each row, such as an
annotation column produced by a review or a detection tool, mark that column
`entities`. Its value is a JSON object (its keys are used), a JSON array of
strings, or one entry per line or semicolon. Every listed string is replaced
wherever it occurs in the row's `free_text` columns, the same way each time,
and the `entities` column gets the same replacements, so it stays consistent
with the text. A JSON list is decoded and written back: listed strings are
replaced in its keys and string values however they were escaped, numbers,
`true`, `false` and `null` are kept, and the result is compact JSON.
Character offsets stored in it are not updated. Each listed string is replaced by what it looks like: one to four
capitalized words (a person, place or organization) become a realistic name,
word by word, so a surname on its own maps like the same surname in a full
name, and known names map like name columns; emails, URLs, IPs, dates, phone
numbers and street addresses use their own patterns; identifiers get new
digits and keep their letters. Anything else in the list, such as a medical
condition or a job title, is kept so the text still means what it said. Set
`scramble_unrecognized: "true"` on the `entities` column to scramble those
too, and the letters of identifiers, at the cost of that meaning. In JSON
files the list is found next to the text, the way a ZIP code finds its city.

```yaml
- name: document
  pattern: free_text
  options: {dates: "true", international_phones: "true", ids: "true"}
- name: annotations
  pattern: entities
  # options: {scramble_unrecognized: "true"}   # also remove conditions, roles, ...
```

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
  type: postgres            # parquet, csv, json, jsonl, sqlite, mysql, postgres, mssql
output:
  type: sqlite              # any of the same; it need not match the source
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

## Word lists

Names, street names and the words that make up company and domain names are
drawn from lists built into the program:

| List | Used for | Built in |
| --- | --- | --- |
| `given` | first names, and the first-name part of emails and usernames | 2,848 U.S. Census first names |
| `family` | surnames, likewise | 6,000 U.S. Census surnames |
| `streets` | the name part of a street address | 384 words |
| `adjectives`, `nouns` | joined to make company and domain words (`bluekite`) | 74 and 79 words |
| `places` | city and ZIP code replacements | every US ZIP code with its city and state; read-only |

To use your own, say names that suit your users' countries, name the files in
the config. Paths are looked up from the folder the config file is in.

```yaml
wordlists:
  given: wordlists/given.txt
  family: wordlists/family.txt
```

A list is a text file with one word per line, made of the letters a to z
only (words are re-cased to match what they replace, and also end up inside
email addresses and domain names). Lines starting with `#` are ignored.
`pseudonom wordlists` lists them and `pseudonom wordlists given` prints one
as a starting point. In the GUI, the **Word lists** page shows every list
and lets you edit, upload, download or reset each; a config exported after
that names the files, and step 3 offers them to save next to it.

Two things to know:

- **The lists are part of the mapping.** The same key with a different list
  gives different replacements. Change lists before sanitized data is shared,
  not between runs that have to agree, and commit the list files with the
  config.
- **A value is replaced by a word of its own length**, so what matters is
  how many words a list has of each length. Where a length has fewer than 75,
  the choices are topped up by joining two shorter words of three letters or
  more (`annmarie`, `oakridge`), so long values still get readable, distinct
  replacements. Lengths under six cannot be split; if their words are all
  taken by other values, a made-up word of that length is used. The Word
  lists page shows how many words there are of each length.

Replacing a name list does not stop the built-in names being recognized as
names when a full name or an email is taken apart.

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

### Keys and foreign keys

Keys that are themselves personal data (an email or username as primary key,
a member number other tables point at) can be replaced, and every row that
refers to them still refers to the same row afterwards. Nothing extra is
needed in the config beyond giving **both ends the same pattern**:

```yaml
  - name: accounts
    columns:
      - {name: username, pattern: username}     # primary key
  - name: sessions
    columns:
      - {name: id, pattern: keep}
      - {name: username, pattern: username}     # references accounts.username
```

This works because a replacement depends only on the value and the key, so
the same username becomes the same new username wherever it appears. During
the run pseudonom:

1. reads the database's foreign keys and refuses to start if a link would
   break: only one end is being replaced, the two ends use different patterns
   or options, or the pattern depends on the rest of the row (`city`,
   `postal_code`, `free_text`, `entities`, `numeric_noise`, and `date` unless
   `consistency: value`);
2. suspends the affected constraints, because while a parent has its new
   value and a child still has the old one the link is genuinely broken, and
   because `ON UPDATE CASCADE` would otherwise rewrite the children a second
   time;
3. restores the constraints and counts orphaned rows. PostgreSQL and SQL
   Server re-check every row as the constraint comes back. If any link no
   longer holds, the run fails.

Suspending means: PostgreSQL drops and re-creates the constraint, SQL Server
disables and re-enables it with a full check, MySQL turns off
`FOREIGN_KEY_CHECKS` for the session. The account needs the rights to do so
(table owner, in practice).

The web UI shows each column's foreign keys (`→ accounts.username` on the
referencing column, `← sessions.username` on the referenced one) and keeps
linked columns on one pattern: choosing a pattern on either end sets it on
every column in the chain, and a mismatch from a loaded config is flagged
with a one-click fix. `pseudonom scan` does the same matching when it
suggests a config. This applies to copy runs too, where a mismatch would not
be an error but would quietly break joins.

A link that is **not declared** as a foreign key in the database cannot be
checked. It still survives if you give both columns the same pattern, but
pseudonom will not notice if you forget one.

Unique columns are handled the same way whether or not they are keys. A
row's replacement may be a value another row has not given up yet; such
values are held back and written once the other row has moved, and a cycle
of rows waiting on each other is broken by moving one of them through a
temporary value.

### Limits of in-place mode

- Each rewritten table needs a **primary key** (SQLite's implicit rowid
  counts). Tables without one can be truncated, or sanitized in copy mode.
- **Keys of a table whose key is replaced are held in memory** for the
  duration of that table, as are values waiting for another row to move.
- A **unique column whose values are tightly packed** (every code from 000
  to 999 in use) takes several statements per row instead of a batched
  update, so it is much slower.
- Uniqueness that spans **several rewritten columns** at once may not be
  resolvable; the run then fails and says so.
- It is **not atomic across the database**. Rows are committed in batches;
  a failure leaves the clone partly sanitized, possibly with foreign keys
  still suspended, and the marker says so. Start again from a fresh clone.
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
| `parquet` | One file (a `.parquet` path), or a directory with one file per table. A new typed schema is written; see [Processing Parquet files](docs/parquet.md). `if_exists` is `fail` or `replace`; Parquet cannot be appended to. |
| `sqlite` | Creates the file and tables. From a SQLite source, tables and indexes are recreated from the original definitions. |
| `postgres`, `mysql`, `mssql` | Inserts into tables that **already exist**: create the schema first, with your migrations. List tables in an order that satisfies foreign keys. |

### Converting between formats

Any source can be written to any output. What changes on the way:

- **A JSON or JSON Lines source** written to anything other than JSON becomes
  one row per record. Nested keys are joined with `.` (`customer.email`), so
  the column names are the same paths the config already uses; an array is one
  column holding the (sanitized) array as JSON text. Every record must be an
  object. Every JSON input requires unique, nonempty object keys. Literal dots
  and `[]` in keys are reserved for nested paths. Scalar records are rejected.
  Table conversion allows up to 4,096 columns (`PSEUDONOM_JSON_MAX_COLUMNS` raises
  the limit, up to 65,536). Records are sanitized as trees
  first, exactly as for a JSON output, so array paths like `orders[].zip`
  still work. Values are written as text.
- **A Parquet file with lists or maps** is read as records, like JSON: nesting
  is kept in JSON outputs, and in other outputs each list or map is one column
  of JSON text. Patterns use paths such as `tags[]` and `items[].sku`; see
  [Processing Parquet files](docs/parquet.md#lists-maps-and-int96).
- **A Parquet source** written to another format gives exact values: decimals
  as exact decimal text (never through a float), UUIDs in their usual
  `8-4-4-4-12` form, times of day as `15:04:05`, 64-bit unsigned integers as
  exact numbers, and binary as `0x…` hex in CSV and JSON. A timestamp marked as
  an instant is written in UTC with a `Z`; a wall-clock timestamp is written
  without a zone, and so is a legacy INT96 timestamp. A struct field is a
  dotted column (`contact.email`); in JSON outputs it stays an object.
- **CSV and JSON sources have no column types.** Written to Parquet, every
  column is a nullable string unless the config gives it a type:

  ```yaml
  columns:
    - {name: id, pattern: keep, parquet_type: int64}
    - {name: amount, pattern: keep, parquet_type: "decimal(12,2)"}
  ```

  A value that does not fit the declared type stops the run.
- **SQLite rounds numbers with more than 15 significant digits** in a numeric
  column. A new SQLite table stores such decimals as `TEXT`; writing one into
  an existing numeric column is refused rather than silently rounded.

## The web UI and security

`pseudonom ui` listens on `127.0.0.1` only. The URL it prints contains a
random token that every request must carry, and requests addressed to any
other hostname are refused, so other sites open in your browser cannot reach
it. Database details typed into the page are held in memory until you stop
the program; they are not written to disk or into the exported config.

Besides the three steps, the page has:

- **Sample run** (step 3): reads the first 10 to 500 rows of each selected
  table, applies the config as a run would, and shows every row before and
  after, with values that came out unchanged highlighted. The sanitized rows
  can be saved as CSV. It writes nothing. One difference from a full run: an
  email, username or hostname in a table with no name columns is matched to
  the people in the sampled rows only, where a run reads every table's names
  first.
- **Patterns**: every pattern with the type of data it is for, a worked
  example, the column names and values it is suggested for, the word lists it
  draws on and whether it can be used on keys. Any value can be tried against
  any pattern.
- **Word lists**: see [Word lists](#word-lists). Lists edited in the page are
  held in memory for the session.

## Threat model: can the output be reversed?

pseudonom pseudonymizes; it does not anonymize. The output is much safer to
hand to developers and tools than production data, but it is not public
data, and it should not be treated as such.

**The key is the whole secret.** Every replacement is derived from the key
with HMAC-SHA256. Knowing how pseudonom works, which anyone can, gives no way
to compute a replacement backwards or to test a guess at an original value.
It follows that:

- With the key, most values can be recovered: digit and identifier
  replacements can be undone directly, names and emails by running candidate
  values forward and matching, and SSNs and phone numbers by trying them all.
  Guard the key like access to production.
- A guessable key is as bad as a leaked one. Any key of 16 characters or
  more is accepted; use `pseudonom keygen`.
- If separate runs do not have to agree with each other, do not keep a key at
  all. With `PSEUDONOM_KEY` unset a random one is used for the run and then
  gone, and nothing can reverse the output.

**What someone without the key can still learn:**

- *What is kept on purpose.* State, a phone number's country and area code,
  a card's issuer prefix, the year of birth, public mail domains
  (`gmail.com`), a MAC address's vendor prefix, URL paths, and every value's
  length, casing, punctuation and accented characters. Columns set to `keep`
  are untouched.
- *Other people, from one known person.* Names are mapped word by word and
  the same everywhere. Someone who can find a row they know (their own, a
  colleague's) learns what "John" became for every John in the data, and
  likewise a surname or a company's email domain.
- *Common values, by counting.* The most frequent replacement surname is
  probably the most frequent real one, and the busiest replacement city in a
  state probably its largest. The consistency that keeps joins working is
  what makes this possible.
- *Individuals, by linking.* Year of birth, state, dates moved by at most
  `max_days`, amounts moved by at most `percent`, and whatever is kept can
  together single a person out for someone holding another dataset to match
  against.
- *Whatever free text still says.* `free_text` replaces emails, phone
  numbers, SSNs, card numbers, IPs, URLs, the row's own names and anything
  listed in an `entities` column, plus dates, international numbers and IDs
  when those options are on. Other names, places and organizations in notes
  pass through.

To reduce these: `null`, `fixed` or `mask` columns nobody needs; use `token`
or `scramble` where realism does not matter; raise `max_days` and `percent`;
give a column its own `namespace` option so its values are not mapped like
the same values elsewhere (at the cost of joins on it).

**In-place runs leave the originals in the database's storage.** Rows are
rewritten with ordinary updates and nothing is cleaned up afterwards, so the
old values can remain in dead row versions, transaction logs, binary logs,
SQLite free pages, and any backup or snapshot taken before the run. They are
not visible through SQL, but they may be to someone holding the database
files or backups. Before handing an in-place-sanitized database on, dump and
restore it into a fresh database (or vacuum it and clear its logs), and do
not pass on earlier backups. Copy mode does not have this problem: only
sanitized values are ever written to the output.

## Performance

Measured with `scripts/loadtest.sh 1000000`: one million fabricated customers
(14 columns, 12 of them replaced) and two million orders that repeat their
customer's email and name, three million rows in all. One 8-core virtual
machine, with each database server in Docker on the same machine.

| | Copy | In place | Peak memory |
| --- | --- | --- | --- |
| CSV (customers only) | 13,300 rows/s | | 292 MB |
| SQLite | 26,200 rows/s | 23,600 rows/s | 346 MB |
| PostgreSQL 16 | 19,800 rows/s | 22,900 rows/s | 330 MB |
| MariaDB 11 | 23,300 rows/s | 19,600 rows/s | 331 MB |
| SQL Server 2022 | 20,900 rows/s | 18,600 rows/s | 329 MB |

So a run of this shape takes roughly a minute per million rows. After every
run the script checks that each order still carries its customer's email,
that no original email is left, and that copy mode and in-place mode
produced the same rows.

What to expect on your own data:

- **Time** is spent mostly on the replacements themselves, one core's worth.
  Wide tables with many replaced columns are slower per row; tables that are
  mostly `keep` are faster. That machine did not expose the CPU's SHA
  instructions, so hardware that does should do better.
- **Memory** grows with the number of distinct emails, usernames and
  hostnames (about 300 bytes of process memory for each here), plus distinct
  names and words.
  Uniqueness of those is tracked for the whole run, and replacements that
  were rebuilt from a name are remembered for other tables. Phone, SSN,
  card, UUID and other number-like patterns keep nothing.
- **In-place updates** are sent many rows at a time. If a server rejects
  that form for a table (an unusual column type, say), the table is updated
  one row per statement instead, which is around ten times slower; the
  report says when this happened and why.
- A **learning pass** reads every table that has both names and emails,
  usernames or hostnames once before anything is written.

## Limits worth knowing

- **Suggestions are not a guarantee.** Auto-detection uses column names and a
  sample of values. Review every column. A column left at `keep` is copied
  as-is.
- **Free text is best effort.** `free_text` finds emails, URLs, IPs, SSNs,
  card and phone numbers, the names in the same row's name columns, and
  (when enabled) dates, international phone numbers and ID-like tokens. It
  does not recognize other people's names, places or organizations in prose
  unless an `entities` column lists them. Measured on 1,000 synthetic
  documents with annotated personal data (NVIDIA Privasis-USA), 93% of the
  annotated strings survived `free_text` alone and 77% with the three
  options. With the annotations as an `entities` column, 25% survived: almost
  all of them conditions, roles and descriptions that are kept by design, and
  about 6% of the names. With `scramble_unrecognized` as well, 0.35% survived,
  but such text no longer reads naturally. Use `null` or `mask` for text you
  cannot risk.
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
- **Memory** grows with the number of distinct emails, usernames and names;
  see [Performance](#performance). Tested to three million rows, not beyond.
- **JSON keys containing `.`** or ending in `[]` cannot be addressed.
- **Database errors are shortened.** When an output database refuses rows,
  the run reports the error code (and, for PostgreSQL, the constraint, table
  and column names) but not the server's message, which can quote the
  rejected value. Look the code up, or check the database's own log.

## Development

```bash
go test ./...             # unit and end-to-end tests on files and SQLite
scripts/integration.sh    # PostgreSQL, MariaDB and SQL Server in Docker
```

Everything in `examples/` and in the tests is fabricated. Do not add real
data, real hostnames or credentials to this repository.

Embedded name and postal data are credited in [NOTICE.md](NOTICE.md). The
code is under the [MIT licence](LICENSE).
