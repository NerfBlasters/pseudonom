package pipeline

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/store"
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
	os.MkdirAll(filepath.Dir(path), 0o755)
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

func shopDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE customers (id INTEGER PRIMARY KEY, first_name TEXT NOT NULL, last_name TEXT, email VARCHAR(80) UNIQUE, zip TEXT, city TEXT, state CHAR(2), created_at DATETIME, avatar BLOB)`,
		`CREATE INDEX idx_email ON customers(email)`,
		`CREATE TABLE orders (order_no INTEGER, line INTEGER, customer_email TEXT REFERENCES customers(email) ON UPDATE CASCADE, ordered_at TEXT, shipped_at TEXT, PRIMARY KEY (order_no, line))`,
		`CREATE TABLE audit_log (raw TEXT)`,
		`CREATE TABLE products (sku TEXT PRIMARY KEY, title TEXT)`,
		`CREATE VIEW v_emails AS SELECT email FROM customers`,
		`INSERT INTO customers VALUES (1,'Alice','Johnson','ajohnson@northwind.example','62704','Springfield','IL','2021-03-04 10:00:00',x'DEADBEEF'),
		                              (2,'Bob','Johnson','bob.johnson@northwind.example','02108','Boston','MA','2021-03-09 11:30:00',NULL),
		                              (3,'Cy','Young',NULL,NULL,NULL,NULL,NULL,NULL)`,
		`INSERT INTO orders VALUES (10,1,'ajohnson@northwind.example','2024-01-10','2024-01-13'),(10,2,'ajohnson@northwind.example','2024-01-10',NULL),(11,1,'bob.johnson@northwind.example','2024-02-01','2024-02-02')`,
		`INSERT INTO audit_log VALUES ('Alice Johnson logged in'), ('Bob Johnson logged in')`,
		`INSERT INTO products VALUES ('SKU-1','Widget')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func inPlaceConfig() *config.Config {
	return &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: "sqlite"},
		Tables: []config.Table{
			{Name: "orders", Columns: cols("order_no", "keep", "line", "keep", "customer_email", "email", "ordered_at", "date", "shipped_at", "date")},
			{Name: "customers", Columns: cols("id", "keep", "first_name", "given_name", "last_name", "family_name", "email", "email",
				"zip", "postal_code", "city", "city", "state", "state", "created_at", "keep", "avatar", "keep")},
			{Name: "audit_log", Truncate: true},
			{Name: "products", Columns: cols("sku", "keep", "title", "keep")},
		}}
}

func dump(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var b strings.Builder
	for _, tbl := range []string{"customers", "orders", "audit_log", "products"} {
		rows, err := db.Query("SELECT * FROM " + tbl + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		names, _ := rows.Columns()
		for rows.Next() {
			vals := make([]sql.NullString, len(names))
			ptrs := make([]any, len(names))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			b.WriteString(tbl)
			for _, v := range vals {
				b.WriteString("|" + v.String)
			}
			b.WriteString("\n")
		}
		rows.Close()
	}
	return b.String()
}

func TestInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "staging.db")
	shopDB(t, path)
	original := dump(t, path)
	getenv := env(map[string]string{"PSEUDONOM_TARGET_PATH": path})
	run := func(cfg *config.Config, o Options) (*Report, error) {
		o.Getenv = getenv
		return Run(context.Background(), cfg, o)
	}
	refused := func(name string, err error, fragment string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, fragment)
		}
		if got := dump(t, path); got != original {
			t.Fatalf("%s: the database was modified by a refused run", name)
		}
	}

	// Every refusal must leave the database exactly as it was.
	_, err := run(inPlaceConfig(), Options{})
	refused("no confirmation", err, "--confirm-database staging.db")
	_, err = run(inPlaceConfig(), Options{ConfirmDatabase: "production.db"})
	refused("wrong confirmation", err, `connection is to "staging.db"`)

	cfg := inPlaceConfig()
	cfg.Tables = cfg.Tables[:3]
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("unlisted table", err, "products")

	cfg = inPlaceConfig()
	cfg.Tables[1].Columns = cfg.Tables[1].Columns[:8]
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("unlisted column", err, "avatar")

	cfg = inPlaceConfig()
	cfg.Tables[1].Columns[0].Pattern = "city"
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("row-dependent pattern on a key", err, "cannot be used on a key")

	// orders.customer_email references customers.email: both or neither.
	cfg = inPlaceConfig()
	cfg.Tables[0].Columns[2].Pattern = "keep"
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("only one end of a foreign key", err, "orders.customer_email references customers.email")
	cfg = inPlaceConfig()
	cfg.Tables[0].Columns[2].Pattern = "scramble"
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("different patterns on the two ends", err, "different patterns")
	cfg = inPlaceConfig()
	cfg.Tables[1] = config.Table{Name: "customers", Truncate: true}
	_, err = run(cfg, Options{ConfirmDatabase: "staging.db"})
	refused("emptying a referenced table", err, "would orphan")

	// The source variables must never be what an in-place run connects to.
	_, err = Run(context.Background(), inPlaceConfig(), Options{ConfirmDatabase: "staging.db",
		Getenv: env(map[string]string{"PSEUDONOM_SOURCE_PATH": path, "PSEUDONOM_OUTPUT_PATH": path})})
	refused("source variables only", err, "PSEUDONOM_TARGET_PATH")

	rep, err := run(inPlaceConfig(), Options{DryRun: true})
	if err != nil || rep.Tables[1].Updated != 3 {
		t.Fatalf("dry run: %v %+v", err, rep)
	}
	refused("dry run", fmt.Errorf("dry run wrote"), "dry run wrote")

	rep, err = run(inPlaceConfig(), Options{ConfirmDatabase: "staging.db"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.InPlace || rep.Database != "staging.db" || rep.Tables[0].Updated != 3 || rep.Tables[1].Rows != 3 || rep.Tables[1].Updated != 3 || !rep.Tables[2].Truncated || rep.Tables[2].Rows != 2 {
		t.Errorf("report: %+v", rep.Tables)
	}
	after := dump(t, path)
	for _, leak := range []string{"Alice", "Bob", "Johnson", "northwind", "Springfield", "62704", "Boston", "logged in", "2024-01-10"} {
		if strings.Contains(after, leak) {
			t.Errorf("the database still contains %q:\n%s", leak, after)
		}
	}
	for _, kept := range []string{"products|SKU-1|Widget", "customers|3|"} {
		if !strings.Contains(after, kept) {
			t.Errorf("%q should have been left alone:\n%s", kept, after)
		}
	}

	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM orders o JOIN customers c ON c.email = o.customer_email`).Scan(&n)
	if n != 3 {
		t.Errorf("%d of 3 order lines still join to their customer", n)
	}
	// The schema is the original one: that is the point of working in place.
	db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('idx_email', 'v_emails', 'orders', 'audit_log')`).Scan(&n)
	if n != 4 {
		t.Errorf("schema objects lost: %d of 4 remain", n)
	}
	var sqlText string
	db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'orders'`).Scan(&sqlText)
	if !strings.Contains(sqlText, "REFERENCES customers(email)") {
		t.Errorf("constraint lost: %s", sqlText)
	}
	var gap int
	db.QueryRow(`SELECT julianday(shipped_at) - julianday(ordered_at) FROM orders WHERE order_no = 10 AND line = 1`).Scan(&gap)
	if gap != 3 {
		t.Errorf("date interval is %d days, want 3", gap)
	}
	var blob []byte
	var created string
	db.QueryRow(`SELECT avatar, CAST(created_at AS TEXT) FROM customers WHERE id = 1`).Scan(&blob, &created)
	if string(blob) != "\xDE\xAD\xBE\xEF" || created != "2021-03-04 10:00:00" {
		t.Errorf("kept columns changed: %x, %q", blob, created)
	}

	// A second run would replace the replacements.
	if _, err := run(inPlaceConfig(), Options{ConfirmDatabase: "staging.db"}); err == nil || !strings.Contains(err.Error(), "already been sanitized") {
		t.Errorf("second run: %v", err)
	}
	if dump(t, path) != after {
		t.Errorf("the refused second run changed the database")
	}

	// In place and copy agree: one key gives one answer either way.
	fresh, copied := filepath.Join(t.TempDir(), "fresh.db"), filepath.Join(t.TempDir(), "copy.db")
	shopDB(t, fresh)
	cp := &config.Config{Version: 1, Source: config.Endpoint{Type: "sqlite", Path: fresh}, Output: config.Endpoint{Type: "sqlite", Path: copied},
		Tables: inPlaceConfig().Tables[:2]}
	if _, err := Run(context.Background(), cp, Options{Getenv: env(nil)}); err != nil {
		t.Fatal(err)
	}
	c2, _ := sql.Open("sqlite", copied)
	defer c2.Close()
	var a, b string
	db.QueryRow(`SELECT first_name || last_name || email || city || zip FROM customers WHERE id = 1`).Scan(&a)
	c2.QueryRow(`SELECT first_name || last_name || email || city || zip FROM customers WHERE id = 1`).Scan(&b)
	if a != b || a == "" {
		t.Errorf("in place gave %q, copy gave %q", a, b)
	}
}

func TestInPlaceNeedsAKeyAndManyBatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.db")
	db, _ := sql.Open("sqlite", path)
	db.Exec(`CREATE TABLE people (tenant TEXT, n INTEGER, email TEXT, PRIMARY KEY (tenant, n)) WITHOUT ROWID`)
	db.Exec(`CREATE TABLE notes (body TEXT)`) // no declared key: SQLite's rowid serves
	tx, _ := db.Begin()
	for i := 0; i < 3500; i++ {
		tx.Exec(`INSERT INTO people VALUES (?, ?, ?)`, fmt.Sprintf("t%d", i%7), i, fmt.Sprintf("user%d@corp.example", i))
		tx.Exec(`INSERT INTO notes VALUES (?)`, fmt.Sprintf("mail user%d@corp.example", i))
	}
	tx.Commit()
	cfg := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: "sqlite", Path: path},
		Tables: []config.Table{
			{Name: "people", Columns: cols("tenant", "keep", "n", "keep", "email", "email")},
			{Name: "notes", Columns: cols("body", "free_text")},
		}}
	rep, err := Run(context.Background(), cfg, Options{Getenv: env(nil), ConfirmDatabase: "big.db"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tables[0].Updated != 3500 || rep.Tables[1].Updated != 3500 {
		t.Errorf("updated %d and %d of 3500", rep.Tables[0].Updated, rep.Tables[1].Updated)
	}
	var distinct, leaked, agree int
	db.QueryRow(`SELECT COUNT(DISTINCT email) FROM people`).Scan(&distinct)
	db.QueryRow(`SELECT (SELECT COUNT(*) FROM people WHERE email LIKE '%corp.example') + (SELECT COUNT(*) FROM notes WHERE body LIKE '%corp.example')`).Scan(&leaked)
	db.QueryRow(`SELECT COUNT(*) FROM people p JOIN notes n ON n.body = 'mail ' || p.email`).Scan(&agree)
	if distinct != 3500 || leaked != 0 || agree != 3500 {
		t.Errorf("distinct %d, leaked %d, notes agreeing with people %d", distinct, leaked, agree)
	}
	db.Close()
}

// Natural keys that are personal data: the key and everything pointing at
// it are replaced, and every link still holds afterwards.
func TestInPlaceRewritesKeysAndTheirForeignKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.db")
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE accounts (username TEXT PRIMARY KEY, first_name TEXT, last_name TEXT, member_no TEXT UNIQUE)`,
		`CREATE TABLE sessions (id INTEGER PRIMARY KEY, username TEXT REFERENCES accounts(username) ON UPDATE CASCADE)`,
		`CREATE TABLE profiles (username TEXT PRIMARY KEY REFERENCES accounts, bio TEXT)`,
		`CREATE TABLE cards (member_no TEXT, slot INTEGER, PRIMARY KEY (member_no, slot), FOREIGN KEY (member_no) REFERENCES accounts(member_no))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	const n = 2600 // several key chunks
	tx, _ := db.Begin()
	for i := 0; i < n; i++ {
		u, m := fmt.Sprintf("user%04d", i), fmt.Sprintf("M-%06d", i*7)
		tx.Exec(`INSERT INTO accounts VALUES (?, 'Alice', 'Johnson', ?)`, u, m)
		tx.Exec(`INSERT INTO sessions (username) VALUES (?), (?)`, u, u)
		tx.Exec(`INSERT INTO profiles VALUES (?, 'bio')`, u)
		tx.Exec(`INSERT INTO cards VALUES (?, 1), (?, 2)`, m, m)
	}
	tx.Exec(`INSERT INTO sessions (username) VALUES (NULL)`)
	tx.Commit()
	// The first account is built from its owner's name; its sessions and
	// profile have no name beside them and must still follow it.
	db.Exec(`UPDATE accounts SET username = 'ajohnson' WHERE username = 'user0000'`)
	db.Exec(`UPDATE sessions SET username = 'ajohnson' WHERE username = 'user0000'`)
	db.Exec(`UPDATE profiles SET username = 'ajohnson' WHERE username = 'user0000'`)

	cfg := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: "sqlite", Path: path},
		Tables: []config.Table{
			{Name: "sessions", Columns: cols("id", "keep", "username", "username")},
			{Name: "cards", Columns: cols("member_no", "scramble", "slot", "keep")},
			{Name: "accounts", Columns: cols("username", "username", "first_name", "given_name", "last_name", "family_name", "member_no", "scramble")},
			{Name: "profiles", Columns: cols("username", "username", "bio", "keep")},
		}}
	rep, err := Run(context.Background(), cfg, Options{Getenv: env(nil), ConfirmDatabase: "keys.db"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ForeignKeys != 3 {
		t.Errorf("verified %d foreign keys, want 3", rep.ForeignKeys)
	}
	count := func(q string) (c int) {
		if err := db.QueryRow(q).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return
	}
	for what, got := range map[string]int{
		"accounts":                 count(`SELECT COUNT(DISTINCT username) FROM accounts`),
		"profiles joined":          count(`SELECT COUNT(*) FROM profiles p JOIN accounts a ON a.username = p.username`),
		"sessions joined (2 each)": count(`SELECT COUNT(*) FROM sessions s JOIN accounts a ON a.username = s.username`) / 2,
		"cards joined (2 each)":    count(`SELECT COUNT(*) FROM cards c JOIN accounts a ON a.member_no = c.member_no`) / 2,
		"distinct member numbers":  count(`SELECT COUNT(DISTINCT member_no) FROM accounts`),
	} {
		if got != n {
			t.Errorf("%s: %d, want %d", what, got, n)
		}
	}
	// Rows keep their rowid, so each can be compared with what it was.
	if same := count(`SELECT COUNT(*) FROM accounts WHERE username = printf('user%04d', rowid - 1) OR member_no = printf('M-%06d', (rowid - 1) * 7)`); same > 3 {
		t.Errorf("%d accounts kept their own username or member number", same)
	}
	if count(`SELECT COUNT(*) FROM sessions WHERE username IS NULL`) != 1 {
		t.Errorf("the NULL foreign key did not stay NULL")
	}
	var user, first, last string
	db.QueryRow(`SELECT a.username, first_name, last_name FROM accounts a JOIN profiles p ON p.username = a.username JOIN sessions s ON s.username = a.username WHERE a.rowid = 1`).Scan(&user, &first, &last)
	if want := strings.ToLower(first[:1] + last); user != want || user == "ajohnson" {
		t.Errorf("the name-derived key became %q; want %q, shared by its profile and sessions", user, want)
	}
}

// Every value of a code in use at once: each replacement is some other row's
// current value, so nothing can move until a cycle is broken.
func TestInPlaceDenseUniqueColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense.db")
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	db.Exec(`CREATE TABLE lockers (code CHAR(3) PRIMARY KEY, n INTEGER UNIQUE, owner TEXT) WITHOUT ROWID`)
	db.Exec(`CREATE TABLE visits (id INTEGER PRIMARY KEY, code CHAR(3) REFERENCES lockers(code), n INTEGER REFERENCES lockers(n))`)
	tx, _ := db.Begin()
	for i := 0; i < 1000; i++ {
		tx.Exec(`INSERT INTO lockers VALUES (?, ?, ?)`, fmt.Sprintf("%03d", i), 1000+i, fmt.Sprintf("owner%d", i))
		tx.Exec(`INSERT INTO visits (code, n) VALUES (?, ?)`, fmt.Sprintf("%03d", i), 1000+i)
	}
	tx.Commit()
	cfg := &config.Config{Version: 1, Mode: config.InPlace, Target: config.Endpoint{Type: "sqlite", Path: path},
		Tables: []config.Table{
			{Name: "lockers", Columns: cols("code", "scramble", "n", "scramble", "owner", "keep")},
			{Name: "visits", Columns: cols("id", "keep", "code", "scramble", "n", "scramble")},
		}}
	if _, err := Run(context.Background(), cfg, Options{Getenv: env(nil), ConfirmDatabase: "dense.db"}); err != nil {
		t.Fatal(err)
	}
	var codes, joined, moved, shaped int
	db.QueryRow(`SELECT COUNT(DISTINCT code) FROM lockers`).Scan(&codes)
	db.QueryRow(`SELECT COUNT(*) FROM visits v JOIN lockers l ON l.code = v.code AND l.n = v.n`).Scan(&joined)
	db.QueryRow(`SELECT COUNT(*) FROM lockers WHERE owner <> 'owner' || CAST(code AS INTEGER)`).Scan(&moved)
	db.QueryRow(`SELECT COUNT(*) FROM lockers WHERE code GLOB '[0-9][0-9][0-9]' AND typeof(n) = 'integer' AND n BETWEEN 1000 AND 9999`).Scan(&shaped)
	if codes != 1000 || joined != 1000 || moved < 990 || shaped != 1000 {
		t.Errorf("distinct codes %d, visits still joined %d, lockers that moved %d, values of the right shape %d; want 1000, 1000, ~1000, 1000", codes, joined, moved, shaped)
	}
}

func TestMatchForeignKeys(t *testing.T) {
	tables := []config.Table{
		{Name: "accounts", Columns: cols("username", "username", "city", "city", "region", "keep")},
		{Name: "sessions", Columns: cols("id", "keep", "username", "keep")},
		{Name: "logins", Columns: cols("session_user", "keep", "city", "keep", "region", "scramble")},
	}
	fks := []store.ForeignKey{
		{Table: "sessions", Column: "username", RefTable: "accounts", RefColumn: "username"},
		{Table: "logins", Column: "session_user", RefTable: "sessions", RefColumn: "username"}, // a chain
		{Table: "logins", Column: "city", RefTable: "accounts", RefColumn: "city"},             // row-dependent pattern
		{Table: "logins", Column: "region", RefTable: "accounts", RefColumn: "region"},         // set on the child only
		{Table: "sessions", Column: "id", RefTable: "elsewhere", RefColumn: "id"},              // table not in the config
	}
	notes := MatchForeignKeys(tables, fks)
	if got := tables[1].Columns[1].Pattern + " " + tables[2].Columns[0].Pattern; got != "username username" {
		t.Errorf("the pattern did not follow the chain: %s", got)
	}
	if tables[2].Columns[1].Pattern != "keep" {
		t.Errorf("a row-dependent pattern was copied to a linked column")
	}
	if tables[0].Columns[2].Pattern != "scramble" {
		t.Errorf("a pattern set on the referencing column was not copied to the referenced one")
	}
	if len(notes) != 3 {
		t.Errorf("notes: %q", notes)
	}
}

func TestWordlistsFromConfig(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "in.csv"), filepath.Join(dir, "out.csv")
	write(t, src, "first,last,email\nAlice,Johnson,alice.johnson@corp.example\nBobby,Smith,bsmith@corp.example\nCarol,Nguyen,carol@corp.example\n")
	write(t, filepath.Join(dir, "lists", "given.txt"), "# five letters each\nzzaaa\nzzbbb\nzzccc\nzzddd\n")
	cfgPath := filepath.Join(dir, "pseudonom.yaml")
	write(t, cfgPath, "version: 1\nsource: {type: csv, path: "+src+"}\noutput: {type: csv, path: "+out+"}\nwordlists:\n  given: lists/given.txt\ntables:\n  - name: in\n    columns:\n      - {name: first, pattern: given_name}\n      - {name: last, pattern: family_name}\n      - {name: email, pattern: email}\n")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), cfg, Options{Getenv: env(map[string]string{"PSEUDONOM_KEY": "0123456789abcdef-lists"})})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Wordlists) != 1 || !strings.Contains(rep.Wordlists[0], "given: your own list of 4 words") {
		t.Errorf("report: %v", rep.Wordlists)
	}
	b, _ := os.ReadFile(out)
	rows := strings.Split(strings.TrimSpace(string(b)), "\n")[1:]
	for _, r := range rows {
		f := strings.Split(r, ",")
		// Every first name is five letters, so each comes from the list, in
		// the original's case, and the email is rebuilt from it.
		if !strings.HasPrefix(f[0], "Zz") || len(f[0]) != 5 {
			t.Errorf("first name %q is not from the custom list", f[0])
		}
		if strings.HasPrefix(f[1], "Zz") {
			t.Errorf("last name %q came from the first-name list", f[1])
		}
	}
	if !strings.HasPrefix(rows[0], "Zz") || !strings.Contains(rows[0], ","+strings.ToLower(strings.Split(rows[0], ",")[0])+".") {
		t.Errorf("email does not follow the replacement name: %s", rows[0])
	}

	// A list the config names must exist and be well formed.
	cfg.Wordlists["given"] = "lists/missing.txt"
	if _, err := Run(context.Background(), cfg, Options{DryRun: true}); err == nil || !strings.Contains(err.Error(), "word list given") {
		t.Errorf("a missing list file should stop the run: %v", err)
	}
	write(t, filepath.Join(dir, "lists", "bad.txt"), "ok\nnot ok!\n")
	cfg.Wordlists["given"] = "lists/bad.txt"
	if _, err := Run(context.Background(), cfg, Options{DryRun: true}); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("a malformed list should stop the run: %v", err)
	}
	if _, err := config.Parse([]byte("version: 1\nsource: {type: csv}\noutput: {type: csv}\nwordlists: {places: x.txt}\ntables: [{name: t}]\n")); err == nil {
		t.Error("a config must not be able to replace the places table")
	}
}

func TestSampleMatchesRun(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "shop.sqlite")
	shopDB(t, db)
	out := filepath.Join(dir, "out.sqlite")
	key := []byte("0123456789abcdef-sample")
	ctx := context.Background()
	src, err := store.OpenSource(ctx, store.Conn{Type: config.SQLite, Path: db})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	cfg := &config.Config{Version: 1, Source: config.Endpoint{Type: config.SQLite, Path: db}, Output: config.Endpoint{Type: config.SQLite, Path: out}}
	tables, _ := src.Tables(ctx)
	for _, name := range tables {
		infos, err := Inspect(ctx, src, name)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Tables = append(cfg.Tables, SuggestTable(name, infos))
	}
	before := dump(t, db)
	res, err := Sample(ctx, src, cfg, engine.New(key), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if dump(t, db) != before {
		t.Fatal("a sample run changed the source")
	}
	if res.Rows != MaxSampleRows || len(res.Tables) != len(cfg.Tables) {
		t.Fatalf("rows %d, tables %d", res.Rows, len(res.Tables))
	}
	if _, err := Run(ctx, cfg, Options{Key: key}); err != nil {
		t.Fatal(err)
	}
	outSrc, err := store.OpenSource(ctx, store.Conn{Type: config.SQLite, Path: out})
	if err != nil {
		t.Fatal(err)
	}
	defer outSrc.Close()
	changed := 0
	for _, st := range res.Tables {
		rows, err := outSrc.Sample(ctx, st.Name, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != len(st.After) || len(st.Before) != len(st.After) {
			t.Fatalf("%s: sample has %d rows, run wrote %d", st.Name, len(st.After), len(rows))
		}
		// The sample covers whole tables here, so it must equal the run.
		for i, row := range rows {
			for j, v := range row {
				want := cell(v)
				got := st.After[i][j]
				if (want == nil) != (got == nil) || (want != nil && *want != *got) {
					t.Errorf("%s row %d %s: sample %v, run %v", st.Name, i, st.Columns[j], show(got), show(want))
				}
				b := st.Before[i][j]
				if st.Patterns[j] == engine.Keep && show(b) != show(got) {
					t.Errorf("%s.%s is kept but changed in the sample", st.Name, st.Columns[j])
				}
				if show(b) != show(got) {
					changed++
				}
			}
		}
	}
	if changed == 0 {
		t.Error("the sample replaced nothing")
	}
}

func show(c *string) string {
	if c == nil {
		return "<nil>"
	}
	return *c
}

// A sample must treat columns the config does not mention as the run would:
// what a run leaves out must not appear in the sample's output either.
func TestSampleHonoursUnknownColumnPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.csv")
	write(t, path, "id,ssn\n1,078-05-1120\n2,219-09-9999\n")
	ctx := context.Background()
	src, err := store.OpenSource(ctx, store.Conn{Type: config.CSV, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	cfg := &config.Config{Version: 1, Tables: []config.Table{{Name: "p", Columns: cols("id", "keep")}}}
	eng := engine.New([]byte("0123456789abcdef-policy"))

	if _, err := Sample(ctx, src, cfg, eng, 10); err == nil || !strings.Contains(err.Error(), "ssn") {
		t.Errorf("with the default policy the sample should fail as the run would: %v", err)
	}
	cfg.Options.OnUnknownColumn = "drop"
	res, err := Sample(ctx, src, cfg, eng, 10)
	if err != nil {
		t.Fatal(err)
	}
	st := res.Tables[0]
	if st.Patterns[1] != Dropped || len(st.Dropped) != 1 || len(st.Unlisted) != 0 {
		t.Fatalf("patterns %v dropped %v unlisted %v", st.Patterns, st.Dropped, st.Unlisted)
	}
	for i, row := range st.After {
		if row[1] != nil {
			t.Errorf("row %d: a dropped column has the value %q in the sample output", i, *row[1])
		}
		if row[0] == nil || *row[0] != *st.Before[i][0] {
			t.Errorf("row %d: the kept column is wrong", i)
		}
	}
	cfg.Options.OnUnknownColumn = "keep"
	res, err = Sample(ctx, src, cfg, eng, 10)
	if err != nil || len(res.Tables[0].Unlisted) != 1 || *res.Tables[0].After[0][1] != "078-05-1120" {
		t.Errorf("keep: %v %+v", err, res)
	}
}

func TestReportProtectsRelatedFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := csvConfig(filepath.Join(dir, "source.csv"), filepath.Join(dir, "by-table"))
	cfg.Dir = dir
	cfg.Wordlists = map[string]string{"given": "given.txt"}
	cfg.Source.Type = config.SQLite
	paths := []string{filepath.Join(dir, "by-table", cfg.Tables[0].Name+".csv"), cfg.Source.Path + "-wal", cfg.WordlistPath("given")}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err == nil {
		paths = append(paths, filepath.Join(alias, "by-table", cfg.Tables[0].Name+".csv"))
	}
	for _, p := range paths {
		if err := CheckReportPath(p, filepath.Join(dir, "config.yaml"), cfg, env(nil)); err == nil {
			t.Errorf("allowed report at %s", p)
		}
	}
}
