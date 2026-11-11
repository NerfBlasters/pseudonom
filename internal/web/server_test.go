package web

import (
	"database/sql"
	"fmt"

	"bytes"
	"context"
	"encoding/json"
	"io"
	_ "modernc.org/sqlite"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func start(t *testing.T) (base, token string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, Options{Ready: func(u string) { ready <- u }}) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case u := <-ready:
		parsed, _ := url.Parse(u)
		return "http://" + parsed.Host, parsed.Query().Get("t")
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start")
	}
	return "", ""
}

func call(t *testing.T, method, u, token string, body any, mutate func(*http.Request)) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, u, rd)
	if token != "" {
		req.Header.Set("X-Pseudonom-Token", token)
	}
	if mutate != nil {
		mutate(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return res.StatusCode, out
}

func TestAccessControl(t *testing.T) {
	base, token := start(t)
	if !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatalf("server is not bound to loopback: %s", base)
	}
	if code, _ := call(t, "GET", base+"/api/meta", "", nil, nil); code != http.StatusForbidden {
		t.Errorf("API without a token: %d", code)
	}
	if code, _ := call(t, "GET", base+"/api/meta", "wrong", nil, nil); code != http.StatusForbidden {
		t.Errorf("API with a wrong token: %d", code)
	}
	if code, _ := call(t, "GET", base+"/", "", nil, nil); code != http.StatusForbidden {
		t.Errorf("page without a token: %d", code)
	}
	// A DNS-rebinding page reaches the listener under its own hostname.
	if code, _ := call(t, "GET", base+"/api/meta", token, nil, func(r *http.Request) { r.Host = "attacker.example" }); code != http.StatusForbidden {
		t.Errorf("foreign Host header: %d", code)
	}
	if code, out := call(t, "GET", base+"/api/meta", token, nil, nil); code != 200 || out["patterns"] == nil {
		t.Errorf("API with the token: %d", code)
	}
	if code, out := call(t, "GET", base+"/?t="+token, "", nil, nil); code != 200 || !strings.Contains(out["_raw"].(string), "<title>pseudonom</title>") {
		t.Errorf("page with the token: %d", code)
	}
}

func TestConfigureExportRun(t *testing.T) {
	base, token := start(t)
	dir := t.TempDir()
	src, out := filepath.Join(dir, "people.csv"), filepath.Join(dir, "people.out.csv")
	os.WriteFile(src, []byte("id,first_name,last_name,email\n1,Alice,Johnson,ajohnson@northwind.example\n2,Bob,Johnson,bob@gmail.com\n"), 0o600)

	code, res := call(t, "POST", base+"/api/connect", token, map[string]string{"type": "csv", "path": src}, nil)
	if code != 200 || len(res["tables"].([]any)) != 1 {
		t.Fatalf("connect: %d %v", code, res)
	}
	code, res = call(t, "GET", base+"/api/table?name=people", token, nil, nil)
	if code != 200 {
		t.Fatalf("table: %d %v", code, res)
	}
	var columns []map[string]string
	for _, c := range res["columns"].([]any) {
		col := c.(map[string]any)
		pattern := "keep"
		if s := col["suggestion"].(map[string]any); s["pattern"] != "" {
			pattern = s["pattern"].(string)
		}
		columns = append(columns, map[string]string{"name": col["name"].(string), "pattern": pattern})
	}
	table := map[string]any{"name": "people", "columns": columns}
	if columns[1]["pattern"] != "given_name" || columns[3]["pattern"] != "email" {
		t.Fatalf("suggestions: %v", columns)
	}

	code, res = call(t, "POST", base+"/api/preview", token, table, nil)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, res)
	}
	after := res["after"].([]any)[0].([]any)
	if after[0] != "1" || after[1] == "Alice" || strings.Contains(after[3].(string), "northwind") {
		t.Errorf("preview row: %v", after)
	}

	cfg := map[string]any{"version": 1, "source": map[string]string{"type": "csv", "path": src},
		"output": map[string]string{"type": "csv", "path": out}, "tables": []any{table}}
	code, res = call(t, "POST", base+"/api/export", token, cfg, nil)
	if code != 200 || !strings.Contains(res["yaml"].(string), "pattern: given_name") {
		t.Fatalf("export: %d %v", code, res)
	}
	code, back := call(t, "POST", base+"/api/import", token, map[string]string{"yaml": res["yaml"].(string)}, nil)
	if code != 200 || len(back["tables"].([]any)) != 1 {
		t.Fatalf("import of the exported config: %d %v", code, back)
	}

	if code, res = call(t, "POST", base+"/api/run", token, map[string]any{"config": cfg, "output": map[string]string{"path": out}}, nil); code != 200 {
		t.Fatalf("run: %d %v", code, res)
	}
	for i := 0; ; i++ {
		_, res = call(t, "GET", base+"/api/job", token, nil, nil)
		if res["running"] == false {
			break
		}
		if i > 200 {
			t.Fatal("run did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if res["error"] != nil {
		t.Fatalf("run failed: %v", res["error"])
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), "Alice") || strings.Contains(string(b), "northwind") || strings.Count(string(b), "\n") != 3 {
		t.Errorf("output:\n%s", b)
	}
	// The preview and the run use one key, so the user gets what they saw.
	if !strings.Contains(string(b), after[3].(string)) {
		t.Errorf("run output differs from the preview: preview %v, output\n%s", after, b)
	}
}

func TestErrorsDoNotEchoPasswords(t *testing.T) {
	base, token := start(t)
	code, res := call(t, "POST", base+"/api/connect", token, map[string]string{
		"type": "postgres", "host": "127.0.0.1", "port": "1", "user": "app", "password": "s3cr3t-Passw0rd", "database": "db"}, nil)
	if code == 200 {
		t.Fatal("connected to a closed port")
	}
	if strings.Contains(res["_raw"].(string), "s3cr3t-Passw0rd") {
		t.Errorf("the password is in the error: %s", res["_raw"])
	}
}

func TestInPlaceNeedsTheDatabaseName(t *testing.T) {
	base, token := start(t)
	path := filepath.Join(t.TempDir(), "staging.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE people (id INTEGER PRIMARY KEY, email TEXT)`)
	db.Exec(`INSERT INTO people VALUES (1, 'alice@northwind.example')`)

	code, res := call(t, "POST", base+"/api/connect", token, map[string]string{"type": "sqlite", "path": path}, nil)
	if code != 200 || res["database"] != "staging.db" {
		t.Fatalf("connect: %d %v", code, res)
	}
	cfg := map[string]any{"version": 1, "mode": "in_place", "target": map[string]string{"type": "sqlite"},
		"tables": []any{map[string]any{"name": "people", "columns": []map[string]string{{"name": "id", "pattern": "keep"}, {"name": "email", "pattern": "email"}}}}}
	code, res = call(t, "POST", base+"/api/export", token, cfg, nil)
	if code != 200 || !strings.Contains(res["yaml"].(string), "mode: in_place") || strings.Contains(res["yaml"].(string), "staging") {
		t.Fatalf("export: %d %v", code, res["yaml"])
	}
	finish := func(confirm string) map[string]any {
		if code, res := call(t, "POST", base+"/api/run", token, map[string]any{"config": cfg, "confirm": confirm}, nil); code != 200 {
			t.Fatalf("run: %d %v", code, res)
		}
		for i := 0; i < 300; i++ {
			_, res := call(t, "GET", base+"/api/job", token, nil, nil)
			if res["running"] == false {
				return res
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("run did not finish")
		return nil
	}
	email := func() (s string) { db.QueryRow(`SELECT email FROM people`).Scan(&s); return }

	for _, wrong := range []string{"", "prod.db"} {
		if res := finish(wrong); res["error"] == nil || email() != "alice@northwind.example" {
			t.Fatalf("confirm %q: error %v, email now %q", wrong, res["error"], email())
		}
	}
	if res := finish("staging.db"); res["error"] != nil {
		t.Fatalf("confirmed run failed: %v", res["error"])
	}
	if got := email(); got == "alice@northwind.example" || !strings.HasSuffix(got, ".example") {
		t.Errorf("email after the in-place run: %q", got)
	}
}

func TestForeignKeysAreReported(t *testing.T) {
	base, token := start(t)
	path := filepath.Join(t.TempDir(), "keys.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE accounts (username TEXT PRIMARY KEY, member_no TEXT UNIQUE)`)
	db.Exec(`CREATE TABLE sessions (id INTEGER PRIMARY KEY, username TEXT REFERENCES accounts(username))`)
	db.Exec(`CREATE TABLE profiles (username TEXT PRIMARY KEY REFERENCES accounts)`)

	code, res := call(t, "POST", base+"/api/connect", token, map[string]string{"type": "sqlite", "path": path}, nil)
	if code != 200 {
		t.Fatalf("connect: %d %v", code, res)
	}
	got := map[string]bool{}
	for _, f := range res["foreign_keys"].([]any) {
		fk := f.(map[string]any)
		got[fmt.Sprintf("%v.%v>%v.%v", fk["table"], fk["column"], fk["ref_table"], fk["ref_column"])] = true
	}
	if len(got) != 2 || !got["sessions.username>accounts.username"] || !got["profiles.username>accounts.username"] {
		t.Errorf("foreign keys: %v", got)
	}
	_, res = call(t, "GET", base+"/api/table?name=accounts", token, nil, nil)
	if pk := res["primary_key"].([]any); len(pk) != 1 || pk[0] != "username" {
		t.Errorf("primary key: %v", res["primary_key"])
	}
	_, meta := call(t, "GET", base+"/api/meta", token, nil, nil)
	only := fmt.Sprint(meta["value_only"])
	if !strings.Contains(only, "username") || !strings.Contains(only, "scramble") || strings.Contains(only, "city") || strings.Contains(only, "free_text") {
		t.Errorf("value_only: %v", only)
	}

	// A CSV has no foreign keys; the field is an empty list, not null.
	csvPath := filepath.Join(t.TempDir(), "p.csv")
	os.WriteFile(csvPath, []byte("a\n1\n"), 0o600)
	_, res = call(t, "POST", base+"/api/connect", token, map[string]string{"type": "csv", "path": csvPath}, nil)
	if fks, ok := res["foreign_keys"].([]any); !ok || len(fks) != 0 {
		t.Errorf("csv foreign keys: %#v", res["foreign_keys"])
	}
}
