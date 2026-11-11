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

	"github.com/NerfBlasters/pseudonom/internal/engine"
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
	if code != 200 || len(back["config"].(map[string]any)["tables"].([]any)) != 1 {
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

func TestBrowse(t *testing.T) {
	base, token := start(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, d := range []string{".xdr-cli/sessions", "data", "datasets"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	for _, f := range []string{".xdr-cli/state.db", ".xdr-cli/notes.txt", ".xdr-cli/.secret.csv", "data/customers.csv", "data/readme.md", ".hidden.json"} {
		os.WriteFile(filepath.Join(home, f), []byte("x"), 0o600)
	}
	list := func(path string, hidden bool) (string, map[string]any) {
		u := base + "/api/browse?path=" + url.QueryEscape(path)
		if hidden {
			u += "&hidden=1"
		}
		code, res := call(t, "GET", u, token, nil, nil)
		if code != 200 {
			return "error: " + fmt.Sprint(res["error"]), res
		}
		var names []string
		for _, e := range res["entries"].([]any) {
			names = append(names, e.(map[string]any)["name"].(string))
		}
		return strings.Join(names, " "), res
	}
	for _, tc := range []struct {
		path   string
		hidden bool
		want   string
	}{
		{home, false, "data datasets"},
		{home, true, ".xdr-cli data datasets .hidden.json"},
		{"~", false, "data datasets"},                         // ~ is the home folder
		{"~/.xdr-cli/", false, "sessions notes.txt state.db"}, // a hidden folder can be entered by name
		{"~/.xdr-cli", true, "sessions .secret.csv notes.txt state.db"},
		{"~/da", false, "data datasets"}, // unfinished name
		{"~/DATAS", false, "datasets"},   // case does not matter
		{"~/.x", false, ".xdr-cli"},      // typing the dot is asking for hidden names
		{"~/.xdr-cli/st", false, "state.db"},
		{"~/data/customers.csv", false, "customers.csv"}, // a complete file path lists that file
		{"~/zzz", false, ""},
	} {
		if got, _ := list(tc.path, tc.hidden); got != tc.want {
			t.Errorf("browse(%q, hidden=%v) = %q, want %q", tc.path, tc.hidden, got, tc.want)
		}
	}
	_, res := list(home, false)
	if res["hidden"] != float64(2) || res["dir"] != home {
		t.Errorf("hidden count %v, dir %v", res["hidden"], res["dir"])
	}
	if _, res := list("~/da", false); res["prefix"] != "da" || res["dir"] != home {
		t.Errorf("unfinished path: prefix %v, dir %v", res["prefix"], res["dir"])
	}
	for _, missing := range []string{"~/nope/", "~/nope/deeper"} {
		if got, _ := list(missing, false); !strings.HasPrefix(got, "error: there is no folder") {
			t.Errorf("browse(%q) = %q", missing, got)
		}
	}

	// Connecting accepts ~ and hands back the full path.
	os.WriteFile(filepath.Join(home, "data/customers.csv"), []byte("a\n1\n"), 0o600)
	code, res := call(t, "POST", base+"/api/connect", token, map[string]string{"type": "csv", "path": "~/data/customers.csv"}, nil)
	if code != 200 || res["path"] != filepath.Join(home, "data/customers.csv") {
		t.Errorf("connect with ~: %d %v", code, res)
	}
	code, res = call(t, "POST", base+"/api/connect", token, map[string]string{"type": "csv", "path": "~/data"}, nil)
	if code == 200 || !strings.Contains(fmt.Sprint(res["error"]), "is a folder") {
		t.Errorf("connect to a folder: %d %v", code, res)
	}
}

func TestSampleRun(t *testing.T) {
	base, token := start(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "people.csv")
	body := "id,first,email\n1,Alice,alice@corp.example\n2,Bob,\n3,Carol,carol@corp.example\n"
	os.WriteFile(src, []byte(body), 0o600)
	cfg := map[string]any{"version": 1, "source": map[string]string{"type": "csv", "path": src},
		"output": map[string]string{"type": "csv", "path": filepath.Join(dir, "out.csv")},
		"tables": []any{map[string]any{"name": "people", "columns": []any{
			map[string]string{"name": "id", "pattern": "keep"},
			map[string]string{"name": "first", "pattern": "given_name"},
			map[string]string{"name": "email", "pattern": "email"}}}}}
	if code, _ := call(t, "POST", base+"/api/sample", token, map[string]any{"config": cfg, "rows": 2}, nil); code != 400 {
		t.Errorf("sample before connecting: %d", code)
	}
	if code, res := call(t, "POST", base+"/api/connect", token, map[string]string{"type": "csv", "path": src}, nil); code != 200 {
		t.Fatalf("connect: %d %v", code, res)
	}
	code, res := call(t, "POST", base+"/api/sample", token, map[string]any{"config": cfg, "rows": 2}, nil)
	if code != 200 {
		t.Fatalf("sample: %d %v", code, res)
	}
	tbl := res["tables"].([]any)[0].(map[string]any)
	before, after := tbl["before"].([]any), tbl["after"].([]any)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("asked for 2 rows, got %d and %d", len(before), len(after))
	}
	b0, a0 := before[0].([]any), after[0].([]any)
	if b0[1] != "Alice" || a0[0] != "1" || a0[1] == "Alice" || len(a0[1].(string)) != 5 || strings.Contains(a0[2].(string), "alice") {
		t.Errorf("row: %v -> %v", b0, a0)
	}
	if p := tbl["patterns"].([]any); p[0] != "keep" || p[1] != "given_name" {
		t.Errorf("patterns: %v", p)
	}
	// Nothing was written and the source is untouched.
	if _, err := os.Stat(filepath.Join(dir, "out.csv")); err == nil {
		t.Error("a sample run wrote the output file")
	}
	if b, _ := os.ReadFile(src); string(b) != body {
		t.Error("a sample run changed the source")
	}
	// The sample agrees with the per-table preview.
	_, prev := call(t, "POST", base+"/api/preview", token, cfg["tables"].([]any)[0], nil)
	if got := prev["after"].([]any)[0].([]any)[1]; got != a0[1] {
		t.Errorf("preview says %v, sample says %v", got, a0[1])
	}
}

func TestPatternReference(t *testing.T) {
	base, token := start(t)
	code, res := call(t, "GET", base+"/api/patterns", token, nil, nil)
	if code != 200 {
		t.Fatalf("patterns: %d %v", code, res)
	}
	seen := map[string]map[string]any{}
	for _, p := range res["patterns"].([]any) {
		m := p.(map[string]any)
		seen[m["name"].(string)] = m
		if m["example"] == "" || m["example"] == nil {
			t.Errorf("%s has no example", m["name"])
		}
	}
	if len(seen) != len(engine.Patterns()) {
		t.Errorf("%d patterns in the reference, %d exist", len(seen), len(engine.Patterns()))
	}
	email := seen["email"]
	if email["after"] == email["example"] || !strings.Contains(email["after"].(string), "@") || email["value_only"] != true {
		t.Errorf("email reference: %v", email)
	}
	if names := email["hint"].(map[string]any)["names"].([]any); len(names) == 0 {
		t.Error("email has no suggested column names")
	}
	if seen["city"]["value_only"] != false || seen["given_name"]["lists"].([]any)[0] != "given" {
		t.Errorf("city / given_name reference: %v %v", seen["city"], seen["given_name"])
	}

	code, res = call(t, "POST", base+"/api/try", token, map[string]any{"pattern": "phone", "value": "(312) 555-0142"}, nil)
	if code != 200 || res["result"] == "(312) 555-0142" || !strings.HasPrefix(res["result"].(string), "(312) ") {
		t.Errorf("try phone: %d %v", code, res)
	}
	if code, _ = call(t, "POST", base+"/api/try", token, map[string]any{"pattern": "nope", "value": "x"}, nil); code != 400 {
		t.Errorf("try with an unknown pattern: %d", code)
	}
}

func TestWordlists(t *testing.T) {
	base, token := start(t)
	try := func() string {
		_, res := call(t, "POST", base+"/api/try", token, map[string]any{"pattern": "given_name", "value": "Alice"}, nil)
		return res["result"].(string)
	}
	builtin := try()

	code, res := call(t, "GET", base+"/api/wordlists", token, nil, nil)
	if code != 200 || len(res["lists"].([]any)) != 6 {
		t.Fatalf("wordlists: %d %v", code, res["_raw"])
	}
	given := res["lists"].([]any)[0].(map[string]any)
	if given["name"] != "given" || given["custom"] != false || given["count"].(float64) < 1000 || len(given["used_by"].([]any)) < 3 {
		t.Errorf("given: %v", given)
	}
	code, res = call(t, "GET", base+"/api/wordlist?name=given", token, nil, nil)
	if code != 200 || !strings.HasPrefix(res["text"].(string), "james\n") {
		t.Fatalf("given text: %d", code)
	}
	original := res["text"].(string)

	// Saving the built-in text back is not a change.
	if _, res = call(t, "PUT", base+"/api/wordlist", token, map[string]string{"name": "given", "text": original}, nil); res["custom"] != false {
		t.Errorf("unchanged list reported as custom: %v", res)
	}
	for _, bad := range []map[string]string{{"name": "given", "text": "ok\nnot ok!\n"}, {"name": "given", "text": "\n"},
		{"name": "places", "text": "x"}, {"name": "nope", "text": "x"}} {
		if code, _ := call(t, "PUT", base+"/api/wordlist", token, bad, nil); code != 400 {
			t.Errorf("saving %v: %d", bad, code)
		}
	}
	if try() != builtin {
		t.Error("a rejected list changed the replacements")
	}

	code, res = call(t, "PUT", base+"/api/wordlist", token, map[string]string{"name": "given", "text": "Zzaaa\nzzbbb\n# note\nzzccc\n"}, nil)
	if code != 200 || res["custom"] != true || res["count"] != float64(3) {
		t.Fatalf("save: %d %v", code, res)
	}
	if got := try(); !strings.HasPrefix(got, "Zz") {
		t.Errorf("after saving a list, Alice became %q", got)
	}
	_, res = call(t, "GET", base+"/api/wordlist?name=given", token, nil, nil)
	if res["text"] != "zzaaa\nzzbbb\nzzccc\n" || res["custom"] != true {
		t.Errorf("stored list: %v", res)
	}
	// An exported config names the list but does not contain it.
	cfg := map[string]any{"version": 1, "source": map[string]string{"type": "csv", "path": "in.csv"}, "output": map[string]string{"type": "csv", "path": "out.csv"},
		"wordlists": map[string]string{"given": "wordlists/given.txt"},
		"tables":    []any{map[string]any{"name": "t", "columns": []any{map[string]string{"name": "a", "pattern": "given_name"}}}}}
	_, res = call(t, "POST", base+"/api/export", token, cfg, nil)
	yaml, _ := res["yaml"].(string)
	if !strings.Contains(yaml, "given: wordlists/given.txt") || strings.Contains(yaml, "zzaaa") {
		t.Errorf("exported config:\n%s", yaml)
	}
	// Loading it back: the file is not on disk, but the list is in the session.
	_, res = call(t, "POST", base+"/api/import", token, map[string]string{"yaml": yaml}, nil)
	if len(res["lists_missing"].([]any)) != 0 {
		t.Errorf("list held in the session reported missing: %v", res["lists_missing"])
	}

	if code, _ = call(t, "DELETE", base+"/api/wordlist?name=given", token, nil, nil); code != 200 {
		t.Errorf("reset: %d", code)
	}
	if try() != builtin {
		t.Error("resetting the list did not bring back the built-in replacements")
	}
	_, res = call(t, "POST", base+"/api/import", token, map[string]string{"yaml": yaml}, nil)
	if m := res["lists_missing"].([]any); len(m) != 1 || m[0] != "given" {
		t.Errorf("a list with no file and no session copy should be reported: %v", res["lists_missing"])
	}
	_, res = call(t, "GET", base+"/api/wordlist?name=places", token, nil, nil)
	if !strings.Contains(res["text"].(string), "\tIL\n") {
		t.Error("places table is not readable")
	}
}
