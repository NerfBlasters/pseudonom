package pipeline

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

const key = "pipeline-test-key-0123456789"

func env(m map[string]string) func(string) string {
	return func(k string) string {
		if k == "PSEUDONOM_KEY" {
			return key
		}
		return m[k]
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func cols(pairs ...string) []config.Column {
	var out []config.Column
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, config.Column{Name: pairs[i], Pattern: pairs[i+1]})
	}
	return out
}

const customersCSV = "id,first_name,last_name,email,city,state,zip,notes\r\n" +
	"1,Alice,Johnson,alice.johnson@northwind.example,Springfield,IL,62704,\"Alice prefers email, not phone\"\r\n" +
	"2,Bob,Johnson,bjohnson@gmail.com,Boston,MA,02108,\r\n" +
	"3,,,,,,,\r\n"

func csvConfig(src, out string) *config.Config {
	return &config.Config{Version: 1,
		Source: config.Endpoint{Type: "csv", Path: src},
		Output: config.Endpoint{Type: "csv", Path: out},
		Tables: []config.Table{{Name: "customers", Columns: cols("id", "keep", "first_name", "given_name",
			"last_name", "family_name", "email", "email", "city", "city", "state", "state", "zip", "postal_code", "notes", "free_text")}},
	}
}

func TestCSVRoundTrip(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "customers.csv"), filepath.Join(dir, "out.csv")
	write(t, src, customersCSV)
	cfg := csvConfig(src, out)
	rep, err := Run(context.Background(), cfg, Options{Getenv: env(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tables[0].Rows != 3 {
		t.Fatalf("rows = %d", rep.Tables[0].Rows)
	}
	raw, _ := os.ReadFile(out)
	got := string(raw)
	for _, leak := range []string{"Alice", "Bob", "Johnson", "northwind", "Springfield", "62704", "02108", "bjohnson"} {
		if strings.Contains(got, leak) {
			t.Errorf("output still contains %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "\r\n") {
		t.Errorf("CRLF line endings were not kept")
	}
	recs, err := csv.NewReader(strings.NewReader(got)).ReadAll()
	if err != nil || len(recs) != 4 {
		t.Fatalf("output is not the same CSV shape: %v, %d records", err, len(recs))
	}
	if recs[1][2] != recs[2][2] {
		t.Errorf("the two Johnsons no longer share a surname: %q, %q", recs[1][2], recs[2][2])
	}
	if recs[1][5] != "IL" || recs[2][5] != "MA" || len(recs[2][6]) != 5 {
		t.Errorf("state or ZIP shape lost: %v", recs[2])
	}
	if !strings.Contains(recs[1][7], recs[1][1]+" prefers email, not phone") {
		t.Errorf("free text does not use the row's replacement name: %q", recs[1][7])
	}
	if strings.Join(recs[3], "") != "3" {
		t.Errorf("blank row gained content: %v", recs[3])
	}

	// A second run with the same key reproduces the file byte for byte.
	out2 := filepath.Join(dir, "out2.csv")
	cfg.Output.Path = out2
	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil)}); err != nil {
		t.Fatal(err)
	}
	raw2, _ := os.ReadFile(out2)
	if string(raw2) != got {
		t.Errorf("same key, different output")
	}
}

func TestGuards(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "customers.csv"), filepath.Join(dir, "out.csv")
	write(t, src, customersCSV)
	run := func(cfg *config.Config) error {
		_, err := Run(context.Background(), cfg, Options{Getenv: env(nil)})
		return err
	}
	wantErr := func(name string, err error, fragment string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, fragment)
		}
	}

	cfg := csvConfig(src, src)
	wantErr("output over source", run(cfg), "is the source file")
	if b, _ := os.ReadFile(src); string(b) != customersCSV {
		t.Fatal("the source file was modified")
	}

	write(t, out, "precious")
	wantErr("existing output", run(csvConfig(src, out)), "already exists")
	if b, _ := os.ReadFile(out); string(b) != "precious" {
		t.Fatal("an existing output was overwritten without if_exists: replace")
	}
	os.Remove(out)

	// A column the config has never heard of stops the run by default.
	cfg = csvConfig(src, out)
	cfg.Tables[0].Columns = cfg.Tables[0].Columns[:7]
	wantErr("unknown column", run(cfg), "notes")
	if _, err := os.Stat(out); err == nil {
		t.Errorf("output was written despite the unknown column")
	}
	cfg.Options.OnUnknownColumn = "drop"
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); strings.Contains(string(b), "notes") || strings.Contains(string(b), "prefers") {
		t.Errorf("dropped column is in the output:\n%s", b)
	}
	os.Remove(out)

	cfg = csvConfig(src, out)
	cfg.Tables[0].Columns = append(cfg.Tables[0].Columns, config.Column{Name: "gone", Pattern: "keep"})
	wantErr("missing column", run(cfg), "gone")

	// A row with more fields than the header has data no pattern covers.
	write(t, src, "a,b\n1,2,surprise\n")
	cfg = &config.Config{Version: 1, Source: config.Endpoint{Type: "csv", Path: src}, Output: config.Endpoint{Type: "csv", Path: out},
		Tables: []config.Table{{Name: "customers", Columns: cols("a", "keep", "b", "keep")}}}
	wantErr("ragged row", run(cfg), "fields")
}

func TestSQLiteKeepsJoinsSchemaAndTypes(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "shop.db"), filepath.Join(dir, "out.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE customers (id INTEGER PRIMARY KEY, first_name TEXT NOT NULL, last_name TEXT, email VARCHAR(80) UNIQUE, zip INTEGER, city TEXT, state CHAR(2), created_at DATETIME, avatar BLOB)`,
		`CREATE INDEX idx_email ON customers(email)`,
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_email TEXT, ordered_at TEXT, shipped_at TEXT, total REAL)`,
		`CREATE TABLE audit_log (id INTEGER PRIMARY KEY, raw TEXT)`,
		`INSERT INTO customers VALUES (1,'Alice','Johnson','ajohnson@northwind.example',62704,'Springfield','IL','2021-03-04 10:00:00',x'DEADBEEF'),
		                              (2,'Bob','Johnson','bob.johnson@northwind.example',2108,'Boston','MA','2021-03-09 11:30:00',NULL),
		                              (3,'Cy','Young',NULL,NULL,NULL,NULL,NULL,NULL)`,
		`INSERT INTO orders VALUES (10,'ajohnson@northwind.example','2024-01-10','2024-01-13',19.99),(11,'bob.johnson@northwind.example','2024-02-01','2024-02-02',250.0),(12,'stranger@elsewhere.example','2024-03-01',NULL,1.5)`,
		`INSERT INTO audit_log VALUES (1,'Alice Johnson logged in')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	// orders is listed first on purpose: it has no name columns, so its
	// emails can only agree with customers' if names are learned up front.
	cfg := &config.Config{Version: 1,
		Source: config.Endpoint{Type: "sqlite", Path: src}, Output: config.Endpoint{Type: "sqlite", Path: out},
		Tables: []config.Table{
			{Name: "orders", Columns: cols("id", "keep", "customer_email", "email", "ordered_at", "date", "shipped_at", "date", "total", "keep")},
			{Name: "customers", Columns: cols("id", "keep", "first_name", "given_name", "last_name", "family_name", "email", "email",
				"zip", "postal_code", "city", "city", "state", "state", "created_at", "keep", "avatar", "keep")},
		}}
	rep, err := Run(context.Background(), cfg, Options{Getenv: env(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SkippedTables) != 1 || rep.SkippedTables[0] != "audit_log" {
		t.Errorf("skipped tables = %v", rep.SkippedTables)
	}

	o, err := sql.Open("sqlite", out)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	var n int
	o.QueryRow(`SELECT COUNT(*) FROM orders o JOIN customers c ON c.email = o.customer_email`).Scan(&n)
	if n != 2 {
		t.Errorf("%d of 2 orders still join to their customer", n)
	}
	o.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('idx_email') OR name = 'audit_log'`).Scan(&n)
	if n != 1 {
		t.Errorf("want the index and not the unlisted table; found %d of them", n)
	}
	var first, last, email, zipType, created string
	var avatar []byte
	o.QueryRow(`SELECT first_name, last_name, email, typeof(zip), CAST(created_at AS TEXT), avatar FROM customers WHERE id = 1`).Scan(&first, &last, &email, &zipType, &created, &avatar)
	if first == "Alice" || last == "Johnson" || strings.Contains(email, "northwind") {
		t.Errorf("customer 1 not sanitized: %s %s %s", first, last, email)
	}
	if want := strings.ToLower(first[:1] + last); !strings.HasPrefix(email, want+"@") {
		t.Errorf("email %q is not initial+surname of %s %s", email, first, last)
	}
	if zipType != "integer" || created != "2021-03-04 10:00:00" || string(avatar) != "\xDE\xAD\xBE\xEF" {
		t.Errorf("types not preserved: zip %s, created_at %q, avatar %x", zipType, created, avatar)
	}
	var nulls int
	o.QueryRow(`SELECT COUNT(*) FROM customers WHERE id = 3 AND email IS NULL AND zip IS NULL AND city IS NULL`).Scan(&nulls)
	if nulls != 1 {
		t.Errorf("NULLs did not stay NULL")
	}
	var ordered, shipped string
	o.QueryRow(`SELECT ordered_at, shipped_at FROM orders WHERE id = 10`).Scan(&ordered, &shipped)
	var gap int
	o.QueryRow(`SELECT julianday(?) - julianday(?)`, shipped, ordered).Scan(&gap)
	if ordered == "2024-01-10" || gap != 3 {
		t.Errorf("dates %s -> %s: want both shifted and still 3 days apart", ordered, shipped)
	}

	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil)}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second run over an existing database: %v", err)
	}
	cfg.Output.Type, cfg.Output.Path = "jsonl", filepath.Join(dir, "export")
	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "export", "customers.jsonl"))
	if err != nil || strings.Count(string(b), "\n") != 3 || !strings.Contains(string(b), `"id":1,"first_name":"`+first+`"`) {
		t.Errorf("JSON Lines export is wrong: %v\n%s", err, b)
	}
}

const accountsJSON = `[
 {"id": 1, "user": {"firstName": "Alice", "lastName": "Johnson", "email": "ajohnson@northwind.example", "phones": ["(312) 555-0142", "312-555-0143"]},
  "addresses": [{"city": "Springfield", "state": "IL", "zip": "62704"}, {"city": "San Francisco", "state": "CA", "zip": "94107"}],
  "score": 12.50, "referrer": null},
 {"id": 2, "user": {"firstName": "Bob", "lastName": "Johnson", "email": "bob@gmail.com", "phones": []},
  "addresses": [{"city": "Boston", "state": "MA", "zip": "02108"}], "score": 3, "referrer": "ajohnson@northwind.example"}
]`

func TestJSONNested(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "accounts.json"), filepath.Join(dir, "out.json")
	write(t, src, accountsJSON)
	cfg := &config.Config{Version: 1,
		Source: config.Endpoint{Type: "json", Path: src}, Output: config.Endpoint{Type: "json", Path: out},
		Tables: []config.Table{{Name: "accounts", Columns: cols("id", "keep", "user.firstName", "given_name", "user.lastName", "family_name",
			"user.email", "email", "user.phones[]", "phone", "addresses[].city", "city", "addresses[].state", "state",
			"addresses[].zip", "postal_code", "score", "keep", "referrer", "email")}}}
	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil)}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(out)
	for _, leak := range []string{"Alice", "Johnson", "northwind", "555-0142", "Springfield", "94107", "Boston"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("output still contains %q", leak)
		}
	}
	if !strings.Contains(string(raw), `"score":12.50`) || !strings.Contains(string(raw), `"referrer":null`) {
		t.Errorf("untouched values were reformatted:\n%s", raw)
	}
	var recs []struct {
		User struct {
			Email  string
			Phones []string
		}
		Addresses []struct{ City, State, Zip string }
		Referrer  *string
	}
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	if recs[1].Referrer == nil || *recs[1].Referrer != recs[0].User.Email {
		t.Errorf("the same email in two records diverged: %v vs %q", recs[1].Referrer, recs[0].User.Email)
	}
	a := recs[0].Addresses
	if len(a) != 2 || a[0].State != "IL" || a[1].State != "CA" || !strings.HasPrefix(a[1].Zip, "9") || !strings.HasPrefix(a[0].Zip, "6") {
		t.Errorf("each address must be resolved against its own siblings: %+v", a)
	}
	if len(recs[0].User.Phones) != 2 || len(recs[1].User.Phones) != 0 {
		t.Errorf("array lengths changed")
	}

	// A path that appears in the data but not in the config stops the run.
	cfg.Tables[0].Columns = cfg.Tables[0].Columns[:9]
	cfg.Output.IfExists = "replace"
	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil)}); err == nil || !strings.Contains(err.Error(), "referrer") {
		t.Errorf("unknown path: %v", err)
	}
	cfg.Output.Type = "csv"
	if err := cfg.Validate(); err == nil {
		t.Errorf("a JSON source must not be writable as CSV")
	}
}

func TestKeyHandling(t *testing.T) {
	cfg := &config.Config{}
	if _, _, err := ResolveKey(cfg, Options{Getenv: func(string) string { return "short" }}); err == nil {
		t.Errorf("a short key must be rejected")
	}
	k1, note, _ := ResolveKey(cfg, Options{Getenv: func(string) string { return "" }})
	k2, _, _ := ResolveKey(cfg, Options{Getenv: func(string) string { return "" }})
	if string(k1) == string(k2) || !strings.Contains(note, "random") {
		t.Errorf("without a key each run must get its own random one")
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "customers.csv"), filepath.Join(dir, "out.csv")
	write(t, src, customersCSV)
	rep, err := Run(context.Background(), csvConfig(src, out), Options{Getenv: env(nil), DryRun: true})
	if err != nil || rep.Tables[0].Rows != 3 {
		t.Fatalf("dry run: %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Errorf("a dry run wrote the output file")
	}
}
