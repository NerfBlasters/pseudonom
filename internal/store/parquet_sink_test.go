package store

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pq "github.com/parquet-go/parquet-go"
)

func newTestParquetSink(t *testing.T, policy, source string) *ParquetSink {
	t.Helper()
	s, e := NewParquetSink(filepath.Join(t.TempDir(), "written.parquet"), policy, source)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestParquetSinkTypedRoundtrip(t *testing.T) {
	s := newTestParquetSink(t, "fail", "postgres")
	cols := []Column{{Name: "z", Type: "int8"}, {Name: "amount", Type: "numeric(22,2)"}, {Name: "when", Type: "timestamptz"}, {Name: "local", Type: "timestamp"}, {Name: "day", Type: "date"}, {Name: "clock", Type: "time"}, {Name: "id", Type: "uuid"}, {Name: "payload", Type: "bytea"}, {Name: "obj", Type: "jsonb"}, {Name: "active", Type: "bool"}, {Name: "a", Type: "unknown", Nullable: true}}
	if e := s.Begin(context.Background(), "table", cols, nil); e != nil {
		t.Fatal(e)
	}
	row := []any{int64(1 << 54), "-123.45", "1970-01-01T03:00:01+03:00", "1970-01-01 00:00:02", "1969-12-31", "01:00:00.000000001", "00000000-0000-0000-0000-000000000001", []byte{255, 0}, `{"v":1}`, true, nil}
	if e := s.Write(row); e != nil {
		t.Fatal(e)
	}
	if e := s.End(); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(s.path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		t.Fatal(e)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	pf, e := pq.OpenFile(f, info.Size())
	if e != nil {
		t.Fatal(e)
	}
	for i, col := range cols {
		if pf.Schema().Columns()[i][0] != col.Name {
			t.Fatal("column order")
		}
	}
	rr := pf.RowGroups()[0].Rows()
	defer rr.Close()
	rows := make([]pq.Row, 1)
	n, e := rr.ReadRows(rows)
	if n != 1 || (e != nil && e != io.EOF) {
		t.Fatal(n, e)
	}
	r := rows[0]
	if r[0].Int64() != 1<<54 || hex.EncodeToString(r[1].ByteArray()) != "ffffffffffffffffcfc7" || r[2].Int64() != 1e6 || r[3].Int64() != 2e6 || r[4].Int32() != -1 || r[5].Int64() != 3600e9+1 || r[6].ByteArray()[15] != 1 || r[7].ByteArray()[0] != 255 || string(r[8].ByteArray()) != row[8] || !r[9].Boolean() || !r[10].IsNull() {
		t.Fatal("typed roundtrip mismatch")
	}
}

func TestParquetSinkRejectsPartialAndRedacts(t *testing.T) {
	s := newTestParquetSink(t, "replace", "csv")
	if e := os.WriteFile(s.path, []byte("existing"), 0600); e != nil {
		t.Fatal(e)
	}
	s.SetColumnOptions(map[string]string{"n": "decimal(10,2)"}, map[string]string{"n": "token"})
	if e := s.Begin(context.Background(), "t", []Column{{Name: "n"}}, nil); e != nil {
		t.Fatal(e)
	}
	if e := s.Write([]any{"2.25"}); e != nil {
		t.Fatal(e)
	}
	e := s.Write([]any{"private-canary"})
	if e == nil || !strings.Contains(e.Error(), `column "n", pattern "token"`) || strings.Contains(e.Error(), "canary") {
		t.Fatal("unexpected diagnostic")
	}
	if s.End() == nil {
		t.Fatal("published after failed write")
	}
	b, e := os.ReadFile(s.path)
	if e != nil || string(b) != "existing" {
		t.Fatal("overwrote destination")
	}
	entries, e := os.ReadDir(filepath.Dir(s.path))
	if e != nil || len(entries) != 1 {
		t.Fatal("partial file survived")
	}
}

func TestParquetSinkLimitsAndMulti(t *testing.T) {
	t.Setenv("PSEUDONOM_PARQUET_MAX_ROWS", "1")
	s := newTestParquetSink(t, "replace", "json")
	s.Multi = true
	cols := []Column{{Name: "root.x"}}
	for _, table := range []string{"x/y", "second"} {
		if e := s.Begin(context.Background(), table, cols, nil); e != nil {
			t.Fatal(e)
		}
		if e := s.Write([]any{nil}); e != nil {
			t.Fatal(e)
		}
		if e := s.End(); e != nil {
			t.Fatal(e)
		}
	}
	if e := s.Begin(context.Background(), "x_y", cols, nil); e == nil {
		t.Fatal("filename collision")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if e := s.Begin(ctx, "third", cols, nil); e != nil {
		t.Fatal(e)
	}
	cancel()
	if !errors.Is(s.End(), context.Canceled) {
		t.Fatal("cancel")
	}
	if e := s.Begin(context.Background(), "third", cols, nil); e != nil {
		t.Fatal(e)
	}
	if e := s.Write([]any{"0001"}); e != nil {
		t.Fatal(e)
	}
	if e := s.Write([]any{"0002"}); e == nil {
		t.Fatal("row limit")
	}
	if _, e := os.Stat(s.TargetPath("third")); !os.IsNotExist(e) {
		t.Fatal("published failed table")
	}
}

func TestParquetSinkInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		typ string
		v   any
	}{
		{"tinyint", 128}, {"int unsigned", "-1"}, {"decimal(2,1)", "+-1"}, {"decimal(3,2)", "10"}, {"decimal(3,2)", 1.22}, {"timestamp_ms_utc", "1970-01-01T00:00:00.0001Z"}, {"timestamp", "1970-01-01T00:00:00Z"}, {"datetimeoffset(7)", "0001-01-01T00:00:00Z"}, {"date", "1900-02-29"}, {"time", "25:00:00"}, {"json", "{"}, {"uuid", "abc"}, {"bytea", "text"}, {"text", string([]byte{255})},
	} {
		f, e := parquetSinkField(Column{Type: tc.typ}, "mysql", "")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.value(tc.v, 1024); e == nil {
			t.Errorf("%s accepted invalid value", tc.typ)
		}
	}
}

func TestParquetSinkOffsetFraction(t *testing.T) {
	f, e := parquetSinkField(Column{Type: "datetimeoffset(7)"}, "mssql", "")
	if e != nil {
		t.Fatal(e)
	}
	v, e := f.value("2020-01-02T03:04:05.1234567+03:00", 128)
	if e != nil || v.Int64() != 1577923445123456700 {
		t.Fatal("offset plus fractional seconds", e)
	}
	if _, e = f.value("2020-01-02T03:04:05.1234567891+03:00", 128); e == nil {
		t.Fatal("truncated excess precision")
	}
}

func TestParquetSinkConflict(t *testing.T) {
	s := newTestParquetSink(t, "fail", "csv")
	cols := []Column{{Name: "a"}}
	if err := s.Begin(context.Background(), "t", cols, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte("concurrent"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.End(); err == nil {
		t.Fatal("published over existing target")
	}
	content, err := os.ReadFile(s.path)
	if err != nil || string(content) != "concurrent" {
		t.Fatal("concurrent target changed")
	}
	s.policy = "replace"
	if err := s.Begin(context.Background(), "t", cols, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.End(); err != nil {
		t.Fatal(err)
	}
	content, err = os.ReadFile(s.path)
	if err != nil || string(content[:4]) != "PAR1" {
		t.Fatal("empty table not published")
	}
	if _, err := NewParquetSink(s.path, "append", "csv"); err == nil {
		t.Fatal("append allowed")
	}
	target := s.path
	s.path = filepath.Join(filepath.Dir(s.path), "link")
	if e := os.Symlink(target, s.path); e != nil {
		t.Skip("symlinks unavailable")
	}
	if err := s.Begin(context.Background(), "t", cols, nil); err == nil {
		t.Fatal("accepted symlink destination")
	}
}

func TestParquetSinkDriverRepresentations(t *testing.T) {
	for _, tc := range []struct {
		source, typ string
		input       any
		want        string
	}{
		{"mysql", "BIT", "\x01", "true"}, {"mysql", "UNSIGNED BIGINT", "18446744073709551615", "-1"},
		{"mssql", "ROWVERSION", string(make([]byte, 8)), string(make([]byte, 8))}, {"mssql", "TIMESTAMP", []byte("testbyte"), "testbyte"},
	} {
		f, e := parquetSinkField(Column{Type: tc.typ}, tc.source, "")
		if e != nil {
			t.Fatal(e)
		}
		v, e := f.value(tc.input, 128)
		if e != nil || v.String() != tc.want {
			t.Errorf("%s driver representation: %v", tc.typ, e)
		}
	}
}

func TestParquetSinkDecimalExponent(t *testing.T) {
	f, e := parquetSinkField(Column{Type: "decimal(4,2)"}, "postgres", "")
	if e != nil {
		t.Fatal(e)
	}
	for _, input := range []string{"12e-2", "0.012E+1", "1200e-4"} {
		v, e := f.value(input, 128)
		if e != nil || hex.EncodeToString(v.ByteArray()) != "000c" {
			t.Errorf("exact decimal exponent: %v", e)
		}
	}
	for _, input := range []string{"1e-3", "1e10000000", "1e--2"} {
		if _, e := f.value(input, 128); e == nil {
			t.Error("invalid scaled decimal accepted")
		}
	}
}

func TestParquetSinkReviewCases(t *testing.T) {
	for _, tc := range []struct {
		source, typ string
		v           any
	}{
		{"sqlite", "decimal(10,2)", 1.5}, {"sqlite", "decimal(10,2)", 1.23},
		{"postgres", "numeric", "999999999999999999.9999"},
		{"sqlite", "datetime", "2024-01-02T03:04:05Z"}, {"sqlite", "datetime", "2024-01-02T03:04:05+05:30"},
		{"mssql", "datetime2", "9999-12-31T23:59:59"}, {"mssql", "datetimeoffset", "0001-01-01T00:00:00Z"},
	} {
		f, e := parquetSinkField(Column{Type: tc.typ}, tc.source, "")
		if e != nil {
			t.Fatal(e)
		}
		v, e := f.value(tc.v, 256)
		if e != nil {
			t.Errorf("%s/%s: %v", tc.source, tc.typ, e)
			continue
		}
		if tc.typ == "numeric" && (f.node.Type().String() != "STRING" || string(v.ByteArray()) != tc.v) {
			t.Error("unconstrained numeric changed")
		}
		if tc.typ == "decimal(10,2)" && v.ByteArray()[len(v.ByteArray())-1] != map[any]byte{1.5: 150, 1.23: 123}[tc.v] {
			t.Error("incorrect decimal")
		}
	}
}
