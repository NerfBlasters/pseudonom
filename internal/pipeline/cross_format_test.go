package pipeline

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	pq "github.com/parquet-go/parquet-go"
	_ "modernc.org/sqlite"
)

// Canaries: values that must never reach an output except where kept on
// purpose. All invented.
const (
	xEmail = "quarrington.canary@larkmoor.test"
	xName  = "Brennagh Quarrington"
	xPhone = "555-0142-7781"
)

type xRow struct {
	ID     int64     `parquet:"id"`
	Email  *string   `parquet:"email,optional"`
	Name   string    `parquet:"name"`
	Amount int64     `parquet:"amount,decimal(2:12)"`
	Big    [16]byte  `parquet:"big,decimal(4:38)"`
	UID    [16]byte  `parquet:"uid,uuid"`
	Day    time.Time `parquet:"day,date"`
	At     int64     `parquet:"at,timestamp(microsecond:utc)"`
	Wall   int64     `parquet:"wall,timestamp(millisecond:local)"`
	Clock  int64     `parquet:"clock,time(microsecond)"`
	Huge   uint64    `parquet:"huge"`
	Blob   []byte    `parquet:"blob"`
	Note   *string   `parquet:"note,optional"`
}

func xParquet(t *testing.T, path string) {
	t.Helper()
	email := xEmail
	var big [16]byte
	for i := range big {
		big[i] = 0xff // -1 unscaled
	}
	big[15] = 0xf6 // -10 unscaled -> -0.0010
	midnight := time.Date(2024, 3, 9, 0, 0, 0, 0, time.UTC)
	rows := []xRow{
		{ID: 1, Email: &email, Name: xName, Amount: -123456, Big: big, UID: [16]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 1, 2, 3, 4, 5, 6, 7, 8},
			Day: midnight, At: midnight.UnixMicro(), Wall: time.Date(2024, 3, 9, 8, 30, 0, 0, time.UTC).UnixMilli(),
			Clock: (13*3600 + 5*60 + 7) * 1e6, Huge: ^uint64(0), Blob: []byte{0, 1, 0xfe}},
		{ID: 2, Name: "Dal‑Veroux Larkmoor", Amount: 5, Day: midnight.AddDate(0, 0, 1), At: midnight.Add(90 * time.Second).UnixMicro(), Huge: 7},
	}
	if err := pq.WriteFile(path, rows); err != nil {
		t.Fatal(err)
	}
}

func xParquetCols() []config.Column {
	return cols("id", "keep", "email", "email", "name", "full_name", "amount", "keep", "big", "keep", "uid", "keep",
		"day", "keep", "at", "keep", "wall", "keep", "clock", "keep", "huge", "keep", "blob", "keep", "note", "keep")
}

func xRun(t *testing.T, cfg *config.Config) {
	t.Helper()
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")}); err != nil {
		t.Fatal(err)
	}
}

func xNoCanary(t *testing.T, path string, canaries ...string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range canaries {
		if strings.Contains(string(b), c) {
			t.Errorf("%s: a source value survived", filepath.Base(path))
		}
	}
}

// The exact text every Parquet type becomes in a CSV file.
func TestParquetToCSVValues(t *testing.T) {
	d := t.TempDir()
	src, out := filepath.Join(d, "people.parquet"), filepath.Join(d, "people.csv")
	xParquet(t, src)
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "csv", Path: out}, Tables: []config.Table{{Name: "people", Columns: xParquetCols()}}})
	xNoCanary(t, out, xEmail, xName)
	f, _ := os.Open(out)
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("rows: %d", len(recs))
	}
	got := map[string]string{}
	for i, h := range recs[0] {
		got[h] = recs[1][i]
	}
	want := map[string]string{
		"id": "1", "amount": "-1234.56", "big": "-0.0010", "uid": "12345678-9abc-def0-0102-030405060708",
		"day": "2024-03-09", "at": "2024-03-09T00:00:00Z", "wall": "2024-03-09T08:30:00", "clock": "13:05:07",
		"huge": "18446744073709551615", "blob": "0x0001fe", "note": "",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
	if !strings.Contains(got["email"], "@") || got["email"] == xEmail {
		t.Errorf("email was not replaced by an email")
	}
	if recs[2][3] != "0.05" || recs[2][1] != "" {
		t.Errorf("second row: amount %q, email %q", recs[2][3], recs[2][1])
	}
}

func TestParquetToJSONLAndSQLite(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "people.parquet")
	xParquet(t, src)
	tbl := []config.Table{{Name: "people", Columns: xParquetCols()}}

	jl := filepath.Join(d, "people.jsonl")
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "jsonl", Path: jl}, Tables: tbl})
	xNoCanary(t, jl, xEmail, xName)
	f, _ := os.Open(jl)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Scan()
	dec := json.NewDecoder(strings.NewReader(sc.Text()))
	dec.UseNumber()
	var rec map[string]any
	if err := dec.Decode(&rec); err != nil {
		t.Fatal(err)
	}
	// Exact decimals are strings; an integer that fits int64 stays a number.
	if rec["amount"] != "-1234.56" || rec["id"] != json.Number("1") || rec["huge"] != json.Number("18446744073709551615") || rec["note"] != nil {
		t.Errorf("jsonl values: amount %v id %v huge %v note %v", rec["amount"], rec["id"], rec["huge"], rec["note"])
	}

	db := filepath.Join(d, "people.db")
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "sqlite", Path: db}, Tables: tbl})
	xNoCanary(t, db, xEmail, xName)
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var amount, uid, wall string
	var blob []byte
	var huge string
	if err := conn.QueryRow(`SELECT CAST(amount AS TEXT), uid, wall, blob, CAST(huge AS TEXT) FROM people WHERE id = 1`).Scan(&amount, &uid, &wall, &blob, &huge); err != nil {
		t.Fatal(err)
	}
	if amount != "-1234.56" || uid != "12345678-9abc-def0-0102-030405060708" || wall != "2024-03-09 08:30:00" || string(blob) != "\x00\x01\xfe" || huge != "18446744073709551615" {
		t.Errorf("sqlite values: amount %q uid %q wall %q blob %x huge %q", amount, uid, wall, blob, huge)
	}
}

func xReadParquet(t *testing.T, path string) (schema string, rows []map[string]any) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	pf, err := pq.OpenFile(f, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	r := pq.NewReader(pf)
	defer r.Close()
	for {
		m := map[string]any{}
		if err := r.Read(&m); err != nil {
			break
		}
		rows = append(rows, m)
	}
	return pf.Schema().String(), rows
}

func TestCSVToParquet(t *testing.T) {
	d := t.TempDir()
	src, out := filepath.Join(d, "people.csv"), filepath.Join(d, "people.parquet")
	write(t, src, "id,name,email,phone\n7,"+xName+","+xEmail+","+xPhone+"\n8,Larkmoor Brennagh,,\n")
	c := cols("id", "keep", "name", "full_name", "email", "email", "phone", "phone")
	c[0].ParquetType = "int64"
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "csv", Path: src},
		Output: config.Endpoint{Type: "parquet", Path: out}, Tables: []config.Table{{Name: "people", Columns: c}}})
	xNoCanary(t, out, xEmail, xName, xPhone)
	schema, rows := xReadParquet(t, out)
	if !strings.Contains(schema, "int64 id") || !strings.Contains(schema, "binary name (STRING)") {
		t.Errorf("schema: %s", schema)
	}
	if len(rows) != 2 || rows[0]["id"] != int64(7) {
		t.Errorf("rows: %v", len(rows))
	}
}

func TestSQLiteToParquetKeepsTypes(t *testing.T) {
	d := t.TempDir()
	src, out := filepath.Join(d, "shop.db"), filepath.Join(d, "orders.parquet")
	conn, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE orders (id INTEGER NOT NULL, email TEXT, total REAL, paid BOOLEAN)`,
		`INSERT INTO orders VALUES (1, '` + xEmail + `', 12.5, 1), (2, NULL, 0.25, 0)`,
	} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	conn.Close()
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "sqlite", Path: src},
		Output: config.Endpoint{Type: "parquet", Path: out},
		Tables: []config.Table{{Name: "orders", Columns: cols("id", "keep", "email", "email", "total", "keep", "paid", "keep")}}})
	xNoCanary(t, out, xEmail)
	schema, rows := xReadParquet(t, out)
	if !strings.Contains(schema, "int64 id") || !strings.Contains(schema, "double total") {
		t.Errorf("schema: %s", schema)
	}
	if len(rows) != 2 || rows[0]["total"] != 12.5 || rows[1]["email"] != nil {
		t.Errorf("rows: %v", rows)
	}
}

const xJSON = `[
 {"user": {"name": "` + xName + `", "email": "` + xEmail + `"}, "tags": ["a", "` + xEmail + `"], "n": 12345678901234567890, "ok": true, "gone": null},
 {"user": {"name": "Dal-Veroux Larkmoor"}, "extra": {"x": 1}}
]`

func xJSONCols() []config.Column {
	return cols("user.name", "full_name", "user.email", "email", "tags[]", "email", "n", "keep", "ok", "keep", "gone", "keep", "extra.x", "keep")
}

func TestJSONToTables(t *testing.T) {
	for _, kind := range []string{"csv", "sqlite", "parquet"} {
		t.Run(kind, func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, "users.json")
			write(t, src, xJSON)
			out := filepath.Join(d, "users."+map[string]string{"csv": "csv", "sqlite": "db", "parquet": "parquet"}[kind])
			xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "json", Path: src},
				Output: config.Endpoint{Type: kind, Path: out}, Tables: []config.Table{{Name: "users", Columns: xJSONCols()}}})
			xNoCanary(t, out, xEmail, xName)
			if kind != "csv" {
				return
			}
			f, _ := os.Open(out)
			defer f.Close()
			recs, err := csv.NewReader(f).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(recs[0], ",") != "user.name,user.email,tags,n,ok,gone,extra.x" {
				t.Errorf("header: %v", recs[0])
			}
			if recs[1][3] != "12345678901234567890" || recs[1][4] != "true" || !strings.HasPrefix(recs[1][2], `["`) || recs[2][6] != "1" || recs[2][1] != "" {
				t.Errorf("rows: %q", recs[1:])
			}
		})
	}
}

func TestJSONToTableGuards(t *testing.T) {
	d := t.TempDir()
	run := func(body string, policy string, c []config.Column) error {
		src, out := filepath.Join(d, "in.json"), filepath.Join(d, "out.csv")
		write(t, src, body)
		os.Remove(out)
		cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "json", Path: src},
			Output: config.Endpoint{Type: "csv", Path: out}, Tables: []config.Table{{Name: "in", Columns: c}}}
		cfg.Options.OnUnknownColumn = policy
		_, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")})
		return err
	}
	// Two keys that flatten to one name: refused, without naming the key.
	err := run(`[{"a.b": "`+xEmail+`", "a": {"b": "x"}}]`, "keep", nil)
	if err == nil || strings.Contains(err.Error(), xEmail) || strings.Contains(err.Error(), "a.b") {
		t.Errorf("collision: %v", err)
	}
	// Dropped paths do not become columns.
	if err := run(`[{"keep": "1", "secret": "`+xEmail+`"}]`, "drop", cols("keep", "keep")); err != nil {
		t.Fatal(err)
	}
	xNoCanary(t, filepath.Join(d, "out.csv"), xEmail, "secret")
	// A record that is not an object cannot be a row.
	if err := run(`["`+xEmail+`"]`, "keep", nil); err == nil || strings.Contains(err.Error(), xEmail) {
		t.Errorf("scalar record: %v", err)
	}
	// Deep nesting is refused instead of exhausting the stack.
	if err := run(strings.Repeat("[", 100000), "keep", nil); err == nil {
		t.Errorf("deep nesting accepted")
	}
}

func TestParquetOutputGuards(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "people.csv")
	write(t, src, "id\n1\n")
	link := filepath.Join(d, "alias.parquet")
	if err := os.Link(src, link); err != nil {
		t.Skip("hard links unsupported")
	}
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "csv", Path: src},
		Output: config.Endpoint{Type: "parquet", Path: link, IfExists: "replace"}, Tables: []config.Table{{Name: "people", Columns: cols("id", "keep")}}}
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")}); err == nil {
		t.Errorf("a hard link to the source was accepted as the output")
	}
	if b, _ := os.ReadFile(src); string(b) != "id\n1\n" {
		t.Errorf("the source was modified")
	}
	cfg.Output.IfExists = "append"
	if err := cfg.Validate(); err == nil {
		t.Errorf("append to Parquet accepted")
	}
}

// Parquet written from other formats: no canary in pages, dictionaries,
// statistics, indexes, the footer or key/value metadata.
func TestParquetFromOtherFormatsNoCanary(t *testing.T) {
	c := privCanaries
	header := "email,given,family,ssn,phone,card,ip"
	pats := cols("email", "email", "given", "given_name", "family", "family_name", "ssn", "ssn",
		"phone", "phone", "card", "credit_card", "ip", "ip_address")
	var csvBody, jsonBody strings.Builder
	csvBody.WriteString(header + "\n")
	jsonBody.WriteString("[")
	for i := 0; i < 300; i++ { // enough rows for dictionaries and statistics
		row := []string{c[0], c[1], c[2], c[3], c[4], c[5], c[6]}
		csvBody.WriteString(strings.Join(row, ",") + "\n")
		if i > 0 {
			jsonBody.WriteString(",")
		}
		jsonBody.WriteString(`{"email":"` + c[0] + `","given":"` + c[1] + `","family":"` + c[2] + `","ssn":"` + c[3] +
			`","phone":"` + c[4] + `","card":"` + c[5] + `","ip":"` + c[6] + `"}`)
	}
	jsonBody.WriteString("]")
	for _, kind := range []string{"csv", "json", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, "people."+kind)
			switch kind {
			case "csv":
				write(t, src, csvBody.String())
			case "json":
				write(t, src, jsonBody.String())
			case "sqlite":
				conn, err := sql.Open("sqlite", src)
				if err != nil {
					t.Fatal(err)
				}
				conn.Exec(`CREATE TABLE people (email TEXT, given TEXT, family TEXT, ssn TEXT, phone TEXT, card TEXT, ip TEXT)`)
				for i := 0; i < 300; i++ {
					if _, err := conn.Exec(`INSERT INTO people VALUES (?,?,?,?,?,?,?)`, c[0], c[1], c[2], c[3], c[4], c[5], c[6]); err != nil {
						t.Fatal(err)
					}
				}
				conn.Close()
			}
			out := filepath.Join(d, "people.parquet")
			xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: kind, Path: src},
				Output: config.Endpoint{Type: "parquet", Path: out}, Tables: []config.Table{{Name: "people", Columns: pats}}})
			if hits := privScan(t, out); len(hits) > 0 {
				t.Errorf("canaries in the output: %v", hits)
			}
			if left := privLeftovers(t, d, "people."+kind, "people.parquet"); len(left) > 0 {
				t.Errorf("files left behind: %v", left)
			}
		})
	}
}

func TestJSONToTableReviewRegressions(t *testing.T) {
	d := t.TempDir()
	run := func(body string, out string) error {
		src := filepath.Join(d, "in.json")
		write(t, src, body)
		kind := map[bool]string{true: "sqlite", false: "csv"}[strings.HasSuffix(out, ".db")]
		if kind == "csv" {
			os.Remove(out)
		}
		cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "json", Path: src},
			Output: config.Endpoint{Type: kind, Path: out, IfExists: "append"}, Tables: []config.Table{{Name: "in"}}}
		if kind == "csv" {
			cfg.Output.IfExists = ""
		}
		cfg.Options.OnUnknownColumn = "keep"
		_, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")})
		return err
	}
	csvOut := filepath.Join(d, "out.csv")
	for name, body := range map[string]string{
		"collision across records": `[{"a.b": "1"}, {"a": {"b": "2"}}]`,
		"empty key":                `[{"": "1"}]`,
		"truncated array":          `[{"n": 1}`,
		"trailing document":        `[{"n": 1}]{"n": 2}`,
		"nested empty key":         `[{"n": "1"}, {"": {"n": "2"}}]`,
	} {
		if err := run(body, csvOut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// An existing SQLite column with numeric affinity would round a long
	// exact number: refused, naming the column only.
	db := filepath.Join(d, "out.db")
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	conn.Exec(`CREATE TABLE "in" (N NUMERIC)`) // SQLite names ignore case
	conn.Close()
	err = run(`[{"n": 12345678901234567890.01}]`, db)
	if err == nil || strings.Contains(err.Error(), "12345678901234567890") {
		t.Errorf("rounding SQLite column: %v", err)
	}
	if err := run(`[{"n": 1234.5}]`, db); err != nil {
		t.Errorf("short number into NUMERIC: %v", err)
	}
}

func TestNonFiniteFloatRefusedBySQLite(t *testing.T) {
	type R struct {
		F float64 `parquet:"f"`
	}
	d := t.TempDir()
	src := filepath.Join(d, "f.parquet")
	if err := pq.WriteFile(src, []R{{1.5}, {math.NaN()}}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "sqlite", Path: filepath.Join(d, "f.db")}, Tables: []config.Table{{Name: "f", Columns: cols("f", "keep")}}}
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")}); err == nil || !strings.Contains(err.Error(), "NaN") {
		t.Errorf("NaN into SQLite: %v", err)
	}
}

func TestJSONRecordPrivacy(t *testing.T) {
	for _, output := range []string{"json", "jsonl", "csv", "sqlite", "parquet"} {
		t.Run(output, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "records.jsonl")
			cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "jsonl", Path: input},
				Output: config.Endpoint{Type: output, Path: filepath.Join(dir, "out."+output), IfExists: "replace"},
				Tables: []config.Table{{Name: "records", Columns: cols("a.b", "keep")}}}
			for name, record := range map[string]string{
				"duplicate":            `{"a":{"b":"one","b":"two"}}`,
				"scalar":               `"unmapped"`,
				"literal dot":          `{"a.b":"unmapped"}`,
				"literal array marker": `{"a[]":"unmapped"}`,
				"truncated object":     `{"a":`,
			} {
				t.Run(name, func(t *testing.T) {
					write(t, input, "{\"a\":{\"b\":\"valid\"}}\n"+record+"\n")
					if _, err := Run(context.Background(), cfg, Options{}); err == nil || !strings.Contains(err.Error(), "record 2") {
						t.Fatalf("expected second record to be rejected, got %v", err)
					}
				})
			}
		})
	}
}
