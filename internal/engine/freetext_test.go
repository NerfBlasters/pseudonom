package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode"
)

type mapRecord map[string]string

func (m mapRecord) Role(_, role string) (string, bool) {
	v, ok := m[role]
	return v, ok
}

func ftCtx(rec Record, opts map[string]string) *Ctx {
	return &Ctx{Rec: rec, Options: opts, Anchor: "row-1"}
}

// Without the new options and without an entities column, free_text must
// produce exactly what it did before, so existing configs and keys keep
// their output.
func TestFreeTextDefaultUnchanged(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	in := "Met on 2024-03-17, passport X1234567, call +44 20 7946 0958 or (217) 555-0142, mail maria.hernandez@acme-widgets.com"
	old := freeTextPattern(0)
	if old.String() != freeTextRes[0].String() {
		t.Fatal("default pattern changed")
	}
	out := e.Apply("free_text", ftCtx(nil, nil), in)
	for _, kept := range []string{"2024-03-17", "X1234567", "+44 20 7946 0958"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q was changed without its option: %s", kept, out)
		}
	}
	for _, gone := range []string{"(217) 555-0142", "maria.hernandez@acme-widgets.com"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived: %s", gone, out)
		}
	}
}

func TestFreeTextDates(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	opts := map[string]string{"dates": "true"}
	cases := []string{"2024-03-17", "03/17/2024", "March 17, 2024", "Mar 17th, 2024", "17 March 2024", "17th of March 2024", "17th day of March 2024"}
	for _, d := range cases {
		out := e.Apply("free_text", ftCtx(nil, opts), "seen on "+d+".")
		if strings.Contains(out, d) {
			t.Errorf("%q not shifted: %s", d, out)
		}
		if !strings.HasPrefix(out, "seen on ") || !strings.HasSuffix(out, ".") {
			t.Errorf("%q: surrounding text changed: %s", d, out)
		}
	}
	// Two dates in one row move by the same number of days, so the interval
	// between them is kept; and they move with the row's date columns.
	out := e.Apply("free_text", ftCtx(nil, opts), "admitted 2024-03-01, discharged 2024-03-11")
	col := e.Apply("date", ftCtx(nil, nil), "2024-03-01")
	if !strings.Contains(out, "admitted "+col) {
		t.Errorf("prose date does not move with the row's date column: %s vs %s", out, col)
	}
	// Not dates: left alone.
	for _, s := range []string{"version 2024", "13/45/2024", "Room 3-12"} {
		if got := e.Apply("free_text", ftCtx(nil, opts), s); got != s {
			t.Errorf("%q changed to %q", s, got)
		}
	}
}

func TestFreeTextInternationalPhones(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	opts := map[string]string{"international_phones": "true"}
	for _, p := range []string{"+44 20 7946 0958", "+91 (22) 2345 6789", "+49-30-901820", "(020) 7946 0958"} {
		out := e.Apply("free_text", ftCtx(nil, opts), "ring "+p+" today")
		if strings.Contains(out, p) {
			t.Errorf("%q not replaced: %s", p, out)
		}
		if len(digitsOnly(out)) != len(digitsOnly(p)) {
			t.Errorf("%q: digit count changed: %s", p, out)
		}
	}
	if got := e.Apply("free_text", ftCtx(nil, opts), "+1 day"); got != "+1 day" {
		t.Errorf("short number changed: %q", got)
	}
}

func TestFreeTextIDs(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	opts := map[string]string{"ids": "true"}
	in := "Passport X1234567, MRN 00451239, policy AB-2023-88411, card 4111 1111 1111 1112; COVID-19 in 2008, room 12A"
	out := e.Apply("free_text", ftCtx(nil, opts), in)
	for _, gone := range []string{"X1234567", "00451239", "AB-2023-88411", "4111 1111 1111 1112"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived: %s", gone, out)
		}
	}
	for _, kept := range []string{"COVID-19", "2008", "room 12A", "Passport ", "MRN "} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q was changed: %s", kept, out)
		}
	}
	again := e.Apply("free_text", ftCtx(nil, opts), "see X1234567")
	if !strings.Contains(out, strings.TrimPrefix(again, "see ")) {
		t.Errorf("the same ID mapped differently: %s / %s", out, again)
	}
}

func entityMap(e *Engine, list string, scramble bool) map[string]string {
	m := map[string]string{}
	for _, p := range e.entityPairs(&Ctx{Anchor: "row-1"}, entityList(list), scramble) {
		m[p.orig] = p.repl
	}
	return m
}

const ftList = `{"Brennagh Quarrington": [{"idx": 0}], "Brennagh": [], "Quarrington": [], "Maria Hernandez": [], "q.bren@example-clinic.org": [], "PX-448812": [], "Larkmoor Animal Care Centre": [], "type 2 diabetes": [], "05/06/2022": [], "12-A, Oak Lane": [], "Ab": []}`

func TestFreeTextEntities(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	rec := mapRecord{RoleEntities: ftList}
	text := "Brennagh Quarrington (q.bren@example-clinic.org, ID PX-448812) of 12-A, Oak Lane visited Larkmoor Animal Care Centre on 05/06/2022. " +
		"Brennagh has type 2 diabetes. Maria Hernandez referred Quarrington. Abbey and Brennaghson are unrelated words."
	out := e.Apply("free_text", ftCtx(rec, nil), text)
	for _, gone := range []string{"Brennagh ", "Quarrington", "q.bren@example-clinic.org", "448812", "Larkmoor", "05/06/2022", "Maria", "Hernandez", "12-A, Oak Lane"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived: %s", gone, out)
		}
	}
	// By default the text keeps its meaning: a listed condition stays, and an
	// identifier keeps its letters.
	for _, kept := range []string{"type 2 diabetes", "PX-", "Brennaghson", "Abbey"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q was changed: %s", kept, out)
		}
	}
	m := entityMap(e, ftList, false)
	// Capitalized entities become realistic names, word by word, and the
	// parts agree with the full name.
	if m["Brennagh Quarrington"] != m["Brennagh"]+" "+m["Quarrington"] {
		t.Errorf("full name %q does not agree with its parts %q + %q", m["Brennagh Quarrington"], m["Brennagh"], m["Quarrington"])
	}
	// Realistic means drawn from the name lists the way name columns are:
	// capitalized letters only (long names may join two list words).
	for _, w := range strings.Fields(m["Brennagh Quarrington"] + " " + m["Larkmoor Animal Care Centre"]) {
		if w != titleCase(strings.ToLower(w)) || strings.IndexFunc(w, func(r rune) bool { return !unicode.IsLetter(r) }) >= 0 {
			t.Errorf("%q is not a realistic name", w)
		}
	}
	if got, want := m["Quarrington"], e.familyName("Quarrington"); got != want {
		t.Errorf("standalone surname %q should map like its role in the full name (%q)", got, want)
	}
	odd := entityMap(e, `["maría.lópez @ clínica.example", "type 2 diabetes"]`, false)
	if odd["maría.lópez @ clínica.example"] == "maría.lópez @ clínica.example" {
		t.Error("an email the email pattern cannot parse was kept")
	}
	if got, want := m["Maria Hernandez"], e.fullName("Maria Hernandez"); got != want {
		t.Errorf("listed name %q, name column %q", got, want)
	}
	// The entity column gets the same replacements and stays valid JSON.
	col := e.Apply("entities", ftCtx(rec, nil), ftList)
	var doc map[string]any
	if err := json.Unmarshal([]byte(col), &doc); err != nil {
		t.Fatalf("entities column is no longer JSON: %v\n%s", err, col)
	}
	for _, k := range []string{m["Brennagh Quarrington"], m["PX-448812"], "type 2 diabetes"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("entities column lacks %q: %s", k, col)
		}
	}
}

// scramble_unrecognized also removes entries that are not names, contact
// details, dates, addresses or identifiers; it is read from the entities
// column, so the text and the list agree.
func TestFreeTextEntitiesScrambleOther(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	m := entityMap(e, ftList, true)
	if m["type 2 diabetes"] == "type 2 diabetes" || strings.HasPrefix(m["PX-448812"], "PX-") {
		t.Errorf("not scrambled: %q %q", m["type 2 diabetes"], m["PX-448812"])
	}
	rec := optRecord{mapRecord{RoleEntities: ftList}, map[string]string{"scramble_unrecognized": "true"}}
	out := e.Apply("free_text", ftCtx(rec, nil), "Brennagh has type 2 diabetes.")
	col := e.Apply("entities", ftCtx(rec, map[string]string{"scramble_unrecognized": "true"}), ftList)
	if strings.Contains(out, "diabetes") || !strings.Contains(out, m["type 2 diabetes"]) || !strings.Contains(col, m["type 2 diabetes"]) {
		t.Errorf("option not applied consistently:\ntext %s\nlist %s", out, col)
	}
}

type optRecord struct {
	mapRecord
	opts map[string]string
}

func (r optRecord) RoleOptions(_, role string) map[string]string {
	if role == RoleEntities {
		return r.opts
	}
	return nil
}

func TestEntitiesFormats(t *testing.T) {
	want := []string{"Maria Hernandez", "PX-448812"}
	for _, in := range []string{`["Maria Hernandez", "PX-448812"]`, "Maria Hernandez\nPX-448812", "Maria Hernandez; PX-448812", `{"PX-448812": 1, "Maria Hernandez": 2}`} {
		got := entityList(in)
		if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("%q: got %q", in, got)
		}
	}
	// Python writes non-ASCII as \u escapes; the column must still match.
	// The fixture is built so the escape cannot be lost: a backslash, "u2011".
	e := New([]byte("free-text-test-key-0123"))
	name := "Dal" + string(rune(0x2011)) + "Veroux Brennagh"
	py := `{"Dal` + "\\" + `u2011Veroux Brennagh": []}`
	if !strings.Contains(py, "\\u2011") {
		t.Fatal("fixture lost its escape")
	}
	out := e.Apply("entities", &Ctx{}, py)
	if strings.Contains(out, "Veroux") || !json.Valid([]byte(out)) {
		t.Errorf("escaped entity not replaced or JSON broken: %s", out)
	}
	var doc map[string]any
	json.Unmarshal([]byte(out), &doc)
	wantKey := entityMap(e, `["`+name+`"]`, false)[name]
	for k := range doc {
		if k != wantKey {
			t.Errorf("escaped key mapped to %q, plain mapping is %q", k, wantKey)
		}
	}
}

// --- regressions found in code review -----------------------------------------

// A listed name inside an email must not split it: the email is replaced
// whole, exactly as without the entity list.
func TestFreeTextEntityInsideEmail(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	text := "write to Maria@example.test or call Maria"
	base := e.Apply("free_text", ftCtx(nil, nil), text)
	out := e.Apply("free_text", ftCtx(mapRecord{RoleEntities: `["Maria"]`}, nil), text)
	if strings.Contains(out, "example.test") || strings.Contains(out, "Maria") {
		t.Errorf("email split or name kept: %s", out)
	}
	baseEmail := strings.Fields(base)[2]
	if !strings.Contains(out, baseEmail) {
		t.Errorf("email replaced differently with an entity list: %q vs baseline %q", out, base)
	}
	// An entity that covers a whole detected match still wins.
	out = e.Apply("free_text", ftCtx(mapRecord{RoleEntities: `["Maria@example.test"]`}, nil), text)
	if strings.Contains(out, "example.test") {
		t.Errorf("listed email kept: %s", out)
	}
	// Overlapping identifiers: a listed number inside a phone number.
	out = e.Apply("free_text", ftCtx(mapRecord{RoleEntities: `["555"]`}, nil), "call (217) 555-0142 now")
	if strings.Contains(out, "0142") {
		t.Errorf("phone split by an entity: %s", out)
	}
}

// Only keys and string values change; literals, numbers and structure stay.
func TestEntitiesJSONStructure(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	in := `{"true": [true, false, null, 12.50, "true"], "Maria": {"n": 1, "text": "Maria said true"}}`
	out := e.Apply("entities", &Ctx{Options: map[string]string{"scramble_unrecognized": "true"}}, in)
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(out))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if strings.Contains(out, "Maria") || strings.Contains(out, `"true"`) {
		t.Errorf("listed strings kept: %s", out)
	}
	for k, v := range doc {
		if arr, ok := v.([]any); ok {
			if len(arr) != 5 || arr[0] != true || arr[1] != false || arr[2] != nil || arr[3] != json.Number("12.50") {
				t.Errorf("literals changed under key %q: %v", k, arr)
			}
		}
	}
}

// Any escape spelling of a listed key is found, because keys are compared
// after decoding; the parsed output must not contain the original.
func TestEntitiesJSONEscapes(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	bs := `\`
	for _, in := range []string{
		`{"` + bs + `u004daria": 1, "Maria": 2}`,
		`{"M` + bs + `u0061ria Lopez": 1, "Maria Lopez": 2}`,
		`["` + bs + `u004d` + bs + `u0061ria", "Maria"]`,
	} {
		out := e.Apply("entities", &Ctx{}, in)
		var doc any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("%s: not JSON: %v", in, err)
		}
		b, _ := json.Marshal(doc)
		if strings.Contains(string(b), "Maria") {
			t.Errorf("%s: original recovered after parsing: %s", in, b)
		}
	}
}

// Two keys that would map to the same key stay distinct.
func TestEntitiesJSONKeyCollision(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	m := entityMap(e, `["Maria"]`, false)
	in := `{"Maria": 1, "` + m["Maria"] + `": 2}`
	out := e.Apply("entities", &Ctx{}, in)
	var doc map[string]int
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc) != 2 {
		t.Errorf("keys collided: %s (%v)", out, err)
	}
}

// Matching cost grows with the text and the list, not their product times
// the occurrences.
func TestFreeTextEntitiesScale(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	e := New([]byte("free-text-test-key-0123"))
	var list []string
	for i := 0; i < 5000; i++ {
		list = append(list, fmt.Sprintf("Entry%05d", i))
	}
	lb, _ := json.Marshal(list)
	text := strings.Repeat("Entry00042 met Entry04999 and Brennagh. ", 20000) // ~800 KB, 40k occurrences
	start := time.Now()
	out := e.Apply("free_text", ftCtx(mapRecord{RoleEntities: string(lb)}, nil), text)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	if strings.Contains(out, "Entry00042") || strings.Contains(out, "Entry04999") {
		t.Error("entities survived")
	}
}

// A valid list whose numbers do not fit float64 is still a JSON list: the
// entity is found, the key and the prose agree, and the number is kept.
func TestEntitiesJSONHugeNumber(t *testing.T) {
	e := New([]byte("free-text-test-key-0123"))
	list := `{"Maria": 1e400, "n": [123456789012345678901234567890]}`
	if got := entityList(list); len(got) != 1 || got[0] != "Maria" { // "n" is under two characters
		t.Fatalf("entities read as %q", got)
	}
	alias := entityMap(e, list, false)["Maria"]
	col := e.Apply("entities", &Ctx{}, list)
	dec := json.NewDecoder(strings.NewReader(col))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, col)
	}
	if v, ok := doc[alias]; !ok || v != json.Number("1e400") {
		t.Errorf("key or number wrong: %s", col)
	}
	if !strings.Contains(col, "123456789012345678901234567890") {
		t.Errorf("big integer changed: %s", col)
	}
	out := e.Apply("free_text", ftCtx(mapRecord{RoleEntities: list}, nil), "Maria signed.")
	if out != alias+" signed." {
		t.Errorf("prose %q, list alias %q", out, alias)
	}
	// Trailing content means it is not one JSON document.
	if _, ok := decodeJSONDoc(`{"a":1} junk`); ok {
		t.Error("trailing content accepted as JSON")
	}
}
