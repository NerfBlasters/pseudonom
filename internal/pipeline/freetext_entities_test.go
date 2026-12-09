package pipeline

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pq "github.com/parquet-go/parquet-go"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

// The entities column and the free_text detectors work the same way in
// every format, because the engine does the work; these runs check the
// plumbing through rows (CSV) and nested JSON paths (JSON Lines).

var ftSecrets = []string{"Brennagh Quarrington", "Brennagh", "PX-448812", "q.bren@example-clinic.org", "05/06/2022", "+44 20 7946 0958", "X1234567"}

const ftText = "Brennagh Quarrington (q.bren@example-clinic.org, ID PX-448812) was seen on 05/06/2022. Brennagh can be reached on +44 20 7946 0958; passport X1234567."
const ftList = `{"Brennagh Quarrington": [], "Brennagh": [], "PX-448812": [], "q.bren@example-clinic.org": []}`

var ftOptions = map[string]string{"dates": "true", "international_phones": "true", "ids": "true"}

func ftRun(t *testing.T, cfg *config.Config) {
	t.Helper()
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("free-text-entities-key-0123")}); err != nil {
		t.Fatal(err)
	}
}

func ftCheck(t *testing.T, where, text, list string) {
	t.Helper()
	for _, s := range ftSecrets {
		if strings.Contains(text, s) || strings.Contains(list, s) {
			t.Errorf("%s: %q survived\ntext: %s\nlist: %s", where, s, text, list)
		}
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(list), &doc); err != nil {
		t.Fatalf("%s: entities column is no longer JSON: %v", where, err)
	}
	for k := range doc {
		if !strings.Contains(text, k) {
			t.Errorf("%s: entity replacement %q is not the one used in the text", where, k)
		}
	}
}

func TestFreeTextEntitiesCSV(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "notes.csv"), filepath.Join(dir, "notes.sanitized.csv")
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	w.Write([]string{"id", "note", "pii"})
	w.Write([]string{"1", ftText, ftList})
	w.Flush()
	os.WriteFile(src, b.Bytes(), 0o600)
	ftRun(t, &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.CSV, Path: src}, Output: config.Endpoint{Type: config.CSV, Path: out},
		Tables: []config.Table{{Name: "notes", Columns: []config.Column{
			{Name: "id", Pattern: "keep"}, {Name: "note", Pattern: "free_text", Options: ftOptions}, {Name: "pii", Pattern: "entities"}}}}})
	got, _ := os.ReadFile(out)
	recs, err := csv.NewReader(bytes.NewReader(got)).ReadAll()
	if err != nil || len(recs) != 2 {
		t.Fatalf("output: %v", err)
	}
	ftCheck(t, "csv", recs[1][1], recs[1][2])
}

// In JSON the entity list is found by position, like a ZIP code finds its
// city: each document's text uses the list next to it.
func TestFreeTextEntitiesJSONL(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "docs.jsonl"), filepath.Join(dir, "docs.sanitized.jsonl")
	other := `{"Maria Hernandez": []}`
	line := func(text, list string) string {
		b, _ := json.Marshal(map[string]any{"doc": map[string]string{"text": text, "pii": list}})
		return string(b)
	}
	os.WriteFile(src, []byte(line(ftText, ftList)+"\n"+line("Maria Hernandez wrote; Brennagh was not named here", other)+"\n"), 0o600)
	ftRun(t, &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.JSONL, Path: src}, Output: config.Endpoint{Type: config.JSONL, Path: out},
		Tables: []config.Table{{Name: "docs", Columns: []config.Column{
			{Name: "doc.text", Pattern: "free_text", Options: ftOptions}, {Name: "doc.pii", Pattern: "entities"}}}}})
	got, _ := os.ReadFile(out)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines", len(lines))
	}
	var r [2]struct{ Doc struct{ Text, Pii string } }
	for i := range r {
		if err := json.Unmarshal([]byte(lines[i]), &r[i]); err != nil {
			t.Fatal(err)
		}
	}
	ftCheck(t, "jsonl", r[0].Doc.Text, r[0].Doc.Pii)
	if strings.Contains(r[1].Doc.Text, "Maria") || strings.Contains(r[1].Doc.Text, "Hernandez") {
		t.Errorf("second document's own entity survived: %s", r[1].Doc.Text)
	}
	// "Brennagh" is listed only for the first document, so the second keeps it.
	if !strings.Contains(r[1].Doc.Text, "Brennagh") {
		t.Errorf("an entity of another record was applied: %s", r[1].Doc.Text)
	}
}

// scramble_unrecognized is set on the entities column; free_text must see it
// through the row (CSV) and through the JSON path lookup alike, or the text
// and the list would disagree.
func TestFreeTextEntitiesScrambleOption(t *testing.T) {
	const text = "Brennagh has type 2 diabetes."
	const list = `{"Brennagh": [], "type 2 diabetes": []}`
	for _, scramble := range []bool{false, true} {
		var opts map[string]string
		if scramble {
			opts = map[string]string{"scramble_unrecognized": "true"}
		}
		check := func(where, gotText, gotList string) {
			kept := strings.Contains(gotText, "type 2 diabetes")
			if kept == scramble {
				t.Errorf("%s scramble=%v: text %q", where, scramble, gotText)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(gotList), &doc); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			for k := range doc {
				if !strings.Contains(gotText, k) {
					t.Errorf("%s scramble=%v: list entry %q not used in text %q", where, scramble, k, gotText)
				}
			}
		}
		dir := t.TempDir()
		// CSV
		src, out := filepath.Join(dir, "n.csv"), filepath.Join(dir, "n.out.csv")
		var b bytes.Buffer
		w := csv.NewWriter(&b)
		w.Write([]string{"note", "pii"})
		w.Write([]string{text, list})
		w.Flush()
		os.WriteFile(src, b.Bytes(), 0o600)
		ftRun(t, &config.Config{Version: config.Version,
			Source: config.Endpoint{Type: config.CSV, Path: src}, Output: config.Endpoint{Type: config.CSV, Path: out},
			Tables: []config.Table{{Name: "n", Columns: []config.Column{{Name: "note", Pattern: "free_text"}, {Name: "pii", Pattern: "entities", Options: opts}}}}})
		got, _ := os.ReadFile(out)
		recs, _ := csv.NewReader(bytes.NewReader(got)).ReadAll()
		check("csv", recs[1][0], recs[1][1])
		// JSON Lines, nested
		jsrc, jout := filepath.Join(dir, "d.jsonl"), filepath.Join(dir, "d.out.jsonl")
		line, _ := json.Marshal(map[string]any{"doc": map[string]string{"text": text, "pii": list}})
		os.WriteFile(jsrc, append(line, '\n'), 0o600)
		ftRun(t, &config.Config{Version: config.Version,
			Source: config.Endpoint{Type: config.JSONL, Path: jsrc}, Output: config.Endpoint{Type: config.JSONL, Path: jout},
			Tables: []config.Table{{Name: "d", Columns: []config.Column{{Name: "doc.text", Pattern: "free_text"}, {Name: "doc.pii", Pattern: "entities", Options: opts}}}}})
		jgot, _ := os.ReadFile(jout)
		var r struct{ Doc struct{ Text, Pii string } }
		json.Unmarshal(jgot, &r)
		check("jsonl", r.Doc.Text, r.Doc.Pii)
	}
}

// The same through Parquet: the entities column is a STRING column beside
// the text, and the option set on it reaches free_text.
func TestFreeTextEntitiesParquet(t *testing.T) {
	type row struct {
		Note string `parquet:"note"`
		Pii  string `parquet:"pii"`
	}
	dir := t.TempDir()
	src, out := filepath.Join(dir, "n.parquet"), filepath.Join(dir, "n.sanitized.parquet")
	if err := pq.WriteFile(src, []row{{ftText, ftList}}); err != nil {
		t.Fatal(err)
	}
	ftRun(t, &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "n", Columns: []config.Column{
			{Name: "note", Pattern: "free_text", Options: ftOptions}, {Name: "pii", Pattern: "entities"}}}}})
	got, err := pq.ReadFile[row](out)
	if err != nil || len(got) != 1 {
		t.Fatalf("output: %v", err)
	}
	ftCheck(t, "parquet", got[0].Note, got[0].Pii)
}
