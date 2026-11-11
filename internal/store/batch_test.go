package store

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

func TestJSONRows(t *testing.T) {
	when := time.Date(2024, 3, 17, 14, 5, 9, 120000000, time.UTC)
	decls := []string{"int", "nvarchar(40)", "date", "datetime2(7)", "datetime", "float"}
	doc, err := jsonRows([]any{
		int64(7), "O'Brien \"x\" <é>\n", when, when, when, 1.5,
		nil, "", nil, nil, nil, json.Number("2"),
	}, 6, decls)
	if err != nil {
		t.Fatal(err)
	}
	// It must be JSON that decodes to what went in.
	var back [][]any
	if err := json.Unmarshal([]byte(doc), &back); err != nil {
		t.Fatalf("%v in %s", err, doc)
	}
	if len(back) != 2 || len(back[0]) != 6 {
		t.Fatalf("shape: %s", doc)
	}
	if back[0][0] != float64(7) || back[0][1] != "O'Brien \"x\" <é>\n" || back[0][2] != "2024-03-17" ||
		back[0][3] != "2024-03-17T14:05:09.12" || back[0][4] != "2024-03-17T14:05:09.120" || back[0][5] != 1.5 {
		t.Errorf("first row: %v", back[0])
	}
	if back[1][0] != nil || back[1][1] != "" || back[1][5] != float64(2) {
		t.Errorf("second row: %v", back[1])
	}
	if doc, _ := jsonRows(nil, 3, decls); doc != "[]" {
		t.Errorf("no rows: %s", doc)
	}
	// Values with no exact JSON form are refused, so the caller falls back.
	for _, bad := range []any{[]byte{1, 2}, math.NaN(), math.Inf(1), struct{}{}} {
		if _, err := jsonRows([]any{bad}, 1, []string{"int"}); err == nil {
			t.Errorf("%T %v should be refused", bad, bad)
		}
	}
	if _, err := jsonRows([]any{when}, 1, []string{"varchar(20)"}); err == nil {
		t.Error("a time for a text column should be refused")
	}
	// json.Marshal would quietly replace bytes that are not UTF-8.
	if _, err := jsonRows([]any{"a\xe9b"}, 1, []string{"nvarchar(max)"}); err == nil {
		t.Error("text that is not valid UTF-8 should be refused")
	}
	// Strings are read at full width so that an over-long one is refused by
	// the column instead of being cut short on the way in.
	for in, want := range map[string]string{"varchar(4)": "nvarchar(max)", "nchar(10)": "nvarchar(max)", "nvarchar(max)": "nvarchar(max)",
		"char(2)": "nvarchar(max)", "int": "int", "decimal(12,2)": "decimal(12,2)", "datetime2(7)": "datetime2(7)", "": ""} {
		if got := wideDecl(in); got != want {
			t.Errorf("wideDecl(%q) = %q, want %q", in, got, want)
		}
	}
	if got := openJSON([]string{"pk0", "nv0"}, []string{"int", "varchar(40)"}); got != "OPENJSON(@p1) WITH (pk0 int '$[0]', nv0 varchar(40) '$[1]')" {
		t.Error(got)
	}
}

func TestUpdateSetSQL(t *testing.T) {
	set := []Column{{Name: "email"}, {Name: "na me"}}
	keys := []string{"id", "region"}
	for kind, want := range map[string]string{
		config.Postgres: `UPDATE "t" AS t SET "email" = v.nv0, "na me" = v.nv1 FROM (VALUES ($1::integer, $2::text, $3::character varying(120), $4::text), ` +
			`($5::integer, $6::text, $7::character varying(120), $8::text)) AS v(pk0, pk1, nv0, nv1) WHERE t."id" = v.pk0 AND t."region" = v.pk1`,
		config.MySQL: "UPDATE `t` AS t JOIN (SELECT ? AS pk0, ? AS pk1, ? AS nv0, ? AS nv1 UNION ALL SELECT ?, ?, ?, ?) AS v " +
			"ON t.`id` = v.pk0 AND t.`region` = v.pk1 SET t.`email` = v.nv0, t.`na me` = v.nv1",
		config.MSSQL: "UPDATE t SET [email] = v.nv0, [na me] = v.nv1 FROM [t] AS t JOIN (VALUES (@p1, @p2, @p3, @p4), (@p5, @p6, @p7, @p8)) " +
			"AS v(pk0, pk1, nv0, nv1) ON t.[id] = v.pk0 AND t.[region] = v.pk1",
	} {
		tgt := &Target{SQLSource: &SQLSource{d: dialects[kind]}}
		got := tgt.updateSetSQL("t", set, keys, []string{"integer", "text", "character varying(120)", "text"}, 2)
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", kind, got, want)
		}
		if n := strings.Count(got, "?") + strings.Count(got, "$") + strings.Count(got, "@p"); n != 8 {
			t.Errorf("%s: %d placeholders, want 8", kind, n)
		}
	}
}
