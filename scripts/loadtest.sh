#!/usr/bin/env bash
# Load test: fabricated customers and orders, run through pseudonom in copy
# mode and in place, on files, SQLite and the three database servers.
#
#   scripts/loadtest.sh [customers] [engines...]
#   scripts/loadtest.sh 1000000 csv sqlite postgres mysql mssql
#
# Twice as many orders as customers are generated, so 1000000 means three
# million rows. Each step prints its wall-clock time and the peak memory of
# the pseudonom process. Servers run one at a time in Docker with their data
# in memory (tmpfs); the passwords below protect nothing but made-up rows on
# loopback, and the container is removed afterwards.
#
# Everything is written into a new directory made with mktemp (under WORK if
# that is set, else the system temporary directory). The script deletes no
# files: it prints the directory at the end for you to remove. It needs about
# 400 bytes per customer, and four times that when SQLite is included.
set -euo pipefail
cd "$(dirname "$0")/.."

N=${1:-1000000}
shift || true
ENGINES=${*:-csv sqlite postgres mysql mssql}
if [ -n "${WORK:-}" ]; then RUN=$(mktemp -d "$WORK/loadtest.XXXXXX"); else RUN=$(mktemp -d); fi
BIN=$RUN/pseudonom
PW='Loadtest-pw-123!'
export PSEUDONOM_KEY=load-test-key-0123456789abcdef

cleanup() { docker rm -f psn-load >/dev/null 2>&1 || true; }
trap cleanup EXIT

go build -o "$BIN" ./cmd/pseudonom
go build -o "$RUN/loadgen" ./scripts/loadgen
echo "generating $N customers and $((2 * N)) orders in $RUN"
"$RUN/loadgen" -customers "$N" -dir "$RUN"

# step <label> <command...>: run, then print seconds and peak resident memory.
step() {
  local label=$1 start peak=0 pid hwm
  shift
  start=$(date +%s.%N)
  "$@" >"$RUN/step.log" 2>&1 &
  pid=$!
  while kill -0 $pid 2>/dev/null; do
    hwm=$(awk '/VmHWM/ {print $2}' /proc/$pid/status 2>/dev/null || true)
    if [ -n "${hwm:-}" ] && [ "$hwm" -gt "$peak" ]; then peak=$hwm; fi
    sleep 0.2
  done
  if ! wait $pid; then
    echo "FAILED: $label"
    tail -5 "$RUN/step.log"
    return 1
  fi
  awk -v l="$label" -v s="$start" -v e="$(date +%s.%N)" -v p="$peak" -v n="$ROWS" \
    'BEGIN { t = e - s; printf "%-34s %7.1f s  %8.0f rows/s  %6.0f MB peak\n", l, t, n / t, p / 1024 }'
}

COLUMNS_YAML='tables:
  - name: customers
    columns:
      - {name: id, pattern: keep}
      - {name: first_name, pattern: given_name}
      - {name: last_name, pattern: family_name}
      - {name: email, pattern: email}
      - {name: phone, pattern: phone}
      - {name: street, pattern: street_address}
      - {name: city, pattern: city}
      - {name: state, pattern: state}
      - {name: zip, pattern: postal_code}
      - {name: dob, pattern: date_of_birth}
      - {name: ssn, pattern: ssn}
      - {name: card_number, pattern: credit_card}
      - {name: balance, pattern: numeric_noise}
      - {name: notes, pattern: free_text}
  - name: orders
    columns:
      - {name: id, pattern: keep}
      - {name: customer_id, pattern: keep}
      - {name: contact_email, pattern: email}
      - {name: ship_name, pattern: full_name}
      - {name: amount, pattern: keep}
      - {name: created_at, pattern: date}'

keep_config() { # <table> <csv header> <output type>: a config that copies a CSV unchanged
  printf 'version: 1\nsource: {type: csv}\noutput: {type: %s, if_exists: append}\ntables:\n  - name: %s\n    columns:\n' "$3" "$1"
  tr ',' '\n' <<<"$2" | sed 's/.*/      - {name: &, pattern: keep}/'
}

schema() { # <dialect>: the two tables, with a unique email and a foreign key
  local ts=TIMESTAMP
  [ "$1" = mssql ] && ts=DATETIME2
  [ "$1" = mysql ] && ts=DATETIME
  cat <<SQL
CREATE TABLE customers (id INT NOT NULL PRIMARY KEY, first_name VARCHAR(40), last_name VARCHAR(40),
  email VARCHAR(120) NOT NULL UNIQUE, phone VARCHAR(30), street VARCHAR(80), city VARCHAR(60), state CHAR(2),
  zip VARCHAR(10), dob DATE, ssn VARCHAR(11), card_number VARCHAR(19), balance DECIMAL(12,2), notes VARCHAR(400));
CREATE TABLE orders (id INT NOT NULL PRIMARY KEY, customer_id INT NOT NULL REFERENCES customers(id),
  contact_email VARCHAR(120), ship_name VARCHAR(90), amount DECIMAL(10,2), created_at $ts);
SQL
}

# The check every engine must pass afterwards: each order still carries the
# email of the customer it points at (so both tables were replaced alike),
# and the first customer's original email is gone.
CHECK="SELECT COUNT(*) FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.contact_email = c.email"
ORIG=$(sed -n 2p "$RUN/customers.csv" | cut -d, -f4)

run_csv() {
  ROWS=$N
  printf 'version: 1\nsource: {type: csv, path: %s}\noutput: {type: csv, path: %s}\n%s\n' "$RUN/customers.csv" "$RUN/customers.out.csv" \
    "$(sed '/- name: orders/,$d' <<<"$COLUMNS_YAML")" >"$RUN/csv.yaml"
  step "csv   copy (customers only)" "$BIN" run -q -c "$RUN/csv.yaml"
  [ "$(wc -l <"$RUN/customers.out.csv")" = "$(wc -l <"$RUN/customers.csv")" ] || { echo "row count differs"; return 1; }
  ! grep -q -F "$ORIG" "$RUN/customers.out.csv" || { echo "an original email survived"; return 1; }
}

run_sqlite() {
  local db=$RUN/prod.sqlite t f
  ROWS=$((3 * N))
  for t in customers orders; do
    keep_config $t "$(head -1 "$RUN/$t.csv")" sqlite >"$RUN/load-$t.yaml"
  done
  load() { for t in customers orders; do PSEUDONOM_SOURCE_PATH=$RUN/$t.csv PSEUDONOM_OUTPUT_PATH=$db "$BIN" run -q -c "$RUN/load-$t.yaml" || return 1; done; }
  schema sqlite | python3 -c 'import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); c.executescript(sys.stdin.read())' "$db"
  step "sqlite load" load
  printf 'version: 1\nsource: {type: sqlite, path: %s}\noutput: {type: sqlite, path: %s}\n%s\n' "$db" "$RUN/dev.sqlite" "$COLUMNS_YAML" >"$RUN/copy.yaml"
  step "sqlite copy" "$BIN" run -q -c "$RUN/copy.yaml"
  printf 'version: 1\nmode: in_place\ntarget: {type: sqlite, path: %s}\n%s\n' "$db" "$COLUMNS_YAML" >"$RUN/inplace.yaml"
  step "sqlite in place" "$BIN" run -q -c "$RUN/inplace.yaml" --confirm-database prod.sqlite
  for f in "$RUN/dev.sqlite" "$db"; do
    python3 - "$f" "$((2 * N))" "$CHECK" "$ORIG" <<'PY'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
n = c.execute(sys.argv[3]).fetchone()[0]
left = c.execute("SELECT COUNT(*) FROM customers WHERE email = ?", (sys.argv[4],)).fetchone()[0]
assert n == int(sys.argv[2]), f"{sys.argv[1]}: {n} orders match their customer's email, expected {sys.argv[2]}"
assert left == 0, "an original email survived"
PY
  done
}

run_server() { # <engine>
  local e=$1 src out t db n left
  cleanup
  case $e in
  postgres)
    docker run -d --name psn-load --tmpfs /var/lib/postgresql/data:rw,size=6g -e POSTGRES_PASSWORD="$PW" -p 127.0.0.1:55440:5432 postgres:16-alpine >/dev/null
    for _ in $(seq 60); do docker exec psn-load pg_isready -q 2>/dev/null && break; sleep 1; done
    sleep 3
    q() { docker exec -i psn-load psql -q -t -A -U postgres -d "$1"; }
    printf 'CREATE DATABASE prod;\nCREATE DATABASE dev;\n' | q postgres
    src="postgres://postgres:$PW@127.0.0.1:55440/prod?sslmode=disable" out="postgres://postgres:$PW@127.0.0.1:55440/dev?sslmode=disable"
    ;;
  mysql)
    docker run -d --name psn-load --tmpfs /var/lib/mysql:rw,size=6g -e MARIADB_ROOT_PASSWORD="$PW" -p 127.0.0.1:55441:3306 mariadb:11 >/dev/null
    for _ in $(seq 90); do docker exec psn-load mariadb -uroot -p"$PW" -e 'select 1' >/dev/null 2>&1 && break; sleep 1; done
    sleep 3
    q() { docker exec -i psn-load mariadb -N -uroot -p"$PW" "$1"; }
    echo 'CREATE DATABASE prod; CREATE DATABASE dev;' | q mysql
    src="mysql://root:$PW@127.0.0.1:55441/prod" out="mysql://root:$PW@127.0.0.1:55441/dev"
    ;;
  mssql)
    docker run -d --name psn-load --tmpfs /var/opt/mssql/data:rw,size=8g -e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD="$PW" -p 127.0.0.1:55442:1433 mcr.microsoft.com/mssql/server:2022-latest >/dev/null
    for _ in $(seq 90); do docker logs psn-load 2>&1 | grep -q 'Recovery is complete' && break; sleep 1; done
    q() { docker exec -i psn-load /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa -P "$PW" -d "$1" -h -1 -W -b; }
    printf 'CREATE DATABASE prod;\nGO\nCREATE DATABASE dev;\nGO\nALTER DATABASE prod SET RECOVERY SIMPLE;\nALTER DATABASE dev SET RECOVERY SIMPLE;\nGO\n' | q master
    src="sqlserver://sa:$PW@127.0.0.1:55442?database=prod&encrypt=disable" out="sqlserver://sa:$PW@127.0.0.1:55442?database=dev&encrypt=disable"
    ;;
  esac
  schema "$e" | q prod
  schema "$e" | q dev
  ROWS=$((3 * N))
  for t in customers orders; do
    keep_config $t "$(head -1 "$RUN/$t.csv")" "$e" >"$RUN/load-$t.yaml"
  done
  load() { for t in customers orders; do PSEUDONOM_SOURCE_PATH=$RUN/$t.csv PSEUDONOM_OUTPUT_DSN=$src "$BIN" run -q -c "$RUN/load-$t.yaml" || return 1; done; }
  step "$e load" load
  printf 'version: 1\nsource: {type: %s}\noutput: {type: %s, if_exists: append}\n%s\n' "$e" "$e" "$COLUMNS_YAML" >"$RUN/copy.yaml"
  PSEUDONOM_SOURCE_DSN=$src PSEUDONOM_OUTPUT_DSN=$out step "$e copy" "$BIN" run -q -c "$RUN/copy.yaml"
  printf 'version: 1\nmode: in_place\ntarget: {type: %s}\n%s\n' "$e" "$COLUMNS_YAML" >"$RUN/inplace.yaml"
  PSEUDONOM_TARGET_DSN=$src step "$e in place" "$BIN" run -q -c "$RUN/inplace.yaml" --confirm-database prod
  for db in dev prod; do
    n=$(echo "$CHECK;" | q $db | head -1 | tr -dc 0-9)
    left=$(echo "SELECT COUNT(*) FROM customers WHERE email = '$ORIG';" | q $db | head -1 | tr -dc 0-9)
    [ "$n" = "$((2 * N))" ] || { echo "$e $db: $n orders match their customer's email, expected $((2 * N))"; return 1; }
    [ "$left" = 0 ] || { echo "$e $db: an original email survived"; return 1; }
  done
  # The copy and the in-place run used the same key and config, so the two
  # databases must now hold the same rows.
  local top="" limit="LIMIT 5000"
  [ "$e" = mssql ] && top="TOP 5000" limit=""
  for t in customers orders; do
    [ "$(echo "SELECT $top * FROM $t ORDER BY id $limit;" | q dev | cksum)" = "$(echo "SELECT $top * FROM $t ORDER BY id $limit;" | q prod | cksum)" ] ||
      { echo "$e: $t differs between the copy and the in-place run"; return 1; }
  done
  cleanup
}

printf '\n%-34s %9s  %15s  %14s\n' step time throughput memory
for e in $ENGINES; do
  case $e in
  csv) run_csv ;;
  sqlite) run_sqlite ;;
  postgres | mysql | mssql) run_server "$e" ;;
  *) echo "unknown engine $e" && exit 2 ;;
  esac
done
echo "all checks passed: every order still matches its customer, and no original email is left"
echo "files are in $RUN; remove that directory when you are done"
