package store

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TableName derives a table name from a file path: "/data/customers.csv"
// is the table "customers".
func TableName(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// CSVSource is a delimited text file with a header row.
type CSVSource struct {
	path   string
	Delim  rune
	CRLF   bool
	BOM    bool
	header []string
}

const bom = "\ufeff"

func openCSV(path string) (*CSVSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	first, err := br.ReadString('\n')
	if err != nil && first == "" {
		return nil, fmt.Errorf("%s is empty", filepath.Base(path))
	}
	s := &CSVSource{path: path, Delim: ','}
	if strings.HasPrefix(first, bom) {
		s.BOM = true
		first = strings.TrimPrefix(first, bom)
	}
	s.CRLF = strings.HasSuffix(first, "\r\n")
	best := 0
	for _, d := range []rune{',', '\t', ';', '|'} {
		if n := strings.Count(first, string(d)); n > best {
			best, s.Delim = n, d
		}
	}
	r := csv.NewReader(strings.NewReader(first))
	r.Comma = s.Delim
	r.LazyQuotes = true
	s.header, err = r.Read()
	if err != nil {
		return nil, fmt.Errorf("reading the header row of %s: %w", filepath.Base(path), err)
	}
	return s, nil
}

func (s *CSVSource) Kind() string { return "csv" }
func (s *CSVSource) Close() error { return nil }

func (s *CSVSource) Tables(context.Context) ([]string, error) {
	return []string{TableName(s.path)}, nil
}

func (s *CSVSource) Columns(context.Context, string) ([]Column, error) {
	cols := make([]Column, len(s.header))
	for i, h := range s.header {
		cols[i] = Column{Name: h, Type: "text", Nullable: true}
	}
	return cols, nil
}

func (s *CSVSource) Count(context.Context, string) (int64, error) { return -1, nil }

func (s *CSVSource) read(ctx context.Context, limit int, fn func([]any) error) error {
	f, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	if s.BOM {
		br.Discard(len(bom))
	}
	r := csv.NewReader(br)
	r.Comma = s.Delim
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	if _, err := r.Read(); err != nil {
		return err
	}
	for n := 0; limit <= 0 || n < limit; n++ {
		rec, err := r.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if len(rec) > len(s.header) {
			line, _ := r.FieldPos(0)
			// The extra fields have no column and so no pattern. Copying
			// them through would let unreviewed data into the output.
			return fmt.Errorf("line %d has %d fields but the header has %d columns", line, len(rec), len(s.header))
		}
		row := make([]any, len(s.header))
		for i := range row {
			if i < len(rec) {
				row[i] = rec[i]
			} else {
				row[i] = ""
			}
		}
		if n%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return nil
}

func (s *CSVSource) Sample(ctx context.Context, _ string, n int) ([][]any, error) {
	var out [][]any
	err := s.read(ctx, n, func(r []any) error { out = append(out, r); return nil })
	return out, err
}

func (s *CSVSource) Read(ctx context.Context, _ string, fn func([]any) error) error {
	return s.read(ctx, 0, fn)
}

// Text renders a value the way file outputs and the UI show it.
func Text(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []byte:
		return "0x" + hex.EncodeToString(t)
	case time.Time:
		if t.Location() == time.Local {
			t = t.UTC()
		}
		if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
			return t.Format("2006-01-02")
		}
		return t.Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}

// typedText is Text, using the column type to tell a timestamp that falls
// on midnight from a date, and a wall-clock timestamp from an instant.
func typedText(v any, colType string) string {
	t, ok := v.(time.Time)
	if !ok {
		return Text(v)
	}
	ct := strings.ToUpper(colType)
	switch {
	case ct == NaiveTimestamp:
		return t.Format("2006-01-02T15:04:05.999999999")
	case ct != "DATE" && (strings.Contains(ct, "TIMESTAMP") || strings.Contains(ct, "DATETIME")):
		return t.UTC().Format(time.RFC3339Nano)
	}
	return Text(v)
}

// FileSink writes each table to a CSV, JSON or JSON Lines file.
type FileSink struct {
	Kind  string // csv, json or jsonl
	Path  string // a file, or a directory when several tables are written
	Multi bool
	Delim rune
	CRLF  bool
	BOM   bool

	f     *os.File
	w     *bufio.Writer
	cw    *csv.Writer
	cols  []Column
	first bool
	strs  []string
}

// TargetPath returns the file a table is written to.
func (s *FileSink) TargetPath(table string) string {
	if !s.Multi {
		return s.Path
	}
	safe := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == 0 {
			return '_'
		}
		return r
	}, table)
	return filepath.Join(s.Path, safe+"."+s.Kind)
}

func (s *FileSink) Begin(_ context.Context, table string, cols []Column, _ []string) error {
	path := s.TargetPath(table)
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	s.f, s.w, s.cols, s.first = f, bufio.NewWriterSize(f, 1<<20), cols, true
	switch s.Kind {
	case "csv":
		if s.BOM {
			s.w.WriteString(bom)
		}
		s.cw = csv.NewWriter(s.w)
		if s.Delim != 0 {
			s.cw.Comma = s.Delim
		}
		s.cw.UseCRLF = s.CRLF
		s.strs = make([]string, len(cols))
		for i, c := range cols {
			s.strs[i] = c.Name
		}
		return s.cw.Write(s.strs)
	case "json":
		s.w.WriteString("[")
	}
	return nil
}

func (s *FileSink) Write(row []any) error {
	if s.Kind == "csv" {
		for i, v := range row {
			s.strs[i] = typedText(v, s.cols[i].Type)
		}
		return s.cw.Write(s.strs)
	}
	obj := &Object{Keys: make([]string, len(row)), Vals: make([]any, len(row))}
	for i, v := range row {
		obj.Keys[i] = s.cols[i].Name
		switch t := v.(type) {
		case []byte, time.Time:
			obj.Vals[i] = typedText(t, s.cols[i].Type)
		default:
			obj.Vals[i] = v
		}
	}
	if s.Kind == "json" {
		if s.first {
			s.w.WriteString("\n  ")
		} else {
			s.w.WriteString(",\n  ")
		}
	}
	s.first = false
	if err := EncodeJSON(s.w, obj); err != nil {
		return err
	}
	if s.Kind == "jsonl" {
		s.w.WriteByte('\n')
	}
	return nil
}

func (s *FileSink) End() error {
	if s.f == nil {
		return nil
	}
	switch s.Kind {
	case "csv":
		s.cw.Flush()
		if err := s.cw.Error(); err != nil {
			return err
		}
	case "json":
		s.w.WriteString("\n]\n")
	}
	if err := s.w.Flush(); err != nil {
		return err
	}
	err := s.f.Close()
	s.f = nil
	return err
}

func (s *FileSink) Close() error {
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	return nil
}

// KindFromPath guesses a file source's type from its extension.
func KindFromPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".parquet":
		return "parquet"
	case ".csv", ".tsv", ".txt":
		return "csv"
	case ".json":
		return "json"
	case ".jsonl", ".ndjson":
		return "jsonl"
	case ".sqlite", ".sqlite3", ".db", ".db3":
		return "sqlite"
	}
	return ""
}

// DefaultOutputPath proposes where to write the sanitized copy of a source
// file: next to it, with ".sanitized" before the extension.
func DefaultOutputPath(srcPath, outKind string) string {
	ext := map[string]string{"parquet": ".parquet", "csv": ".csv", "json": ".json", "jsonl": ".jsonl", "sqlite": ".sqlite"}[outKind]
	if srcPath == "" {
		return "sanitized" + ext
	}
	base := strings.TrimSuffix(srcPath, filepath.Ext(srcPath))
	return base + ".sanitized" + ext
}
