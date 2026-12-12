package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
)

func se(name string, rep format.FieldRepetitionType, children int32) format.SchemaElement {
	e := format.SchemaElement{Name: name}
	e.RepetitionType.V, e.RepetitionType.Valid = rep, true
	if children > 0 {
		e.NumChildren.V, e.NumChildren.Valid = children, true
	}
	return e
}

func leafSE(name string, rep format.FieldRepetitionType) format.SchemaElement {
	e := se(name, rep, 0)
	e.Type.V, e.Type.Valid = format.ByteArray, true
	return e
}

func annotate(e format.SchemaElement, ct deprecated.ConvertedType) format.SchemaElement {
	e.ConvertedType.V, e.ConvertedType.Valid = ct, true
	return e
}

func treePaths(t *testing.T, schema []format.SchemaElement) (string, error) {
	t.Helper()
	root, err := buildRecordTree(schema)
	if err != nil {
		return "", err
	}
	var paths []string
	recordPaths(root, "", func(p string, _ int) { paths = append(paths, p) })
	return strings.Join(paths, ","), nil
}

func TestRecordTreeLayouts(t *testing.T) {
	root := format.SchemaElement{Name: "schema"}
	root.NumChildren.V, root.NumChildren.Valid = 1, true
	for _, c := range []struct {
		name   string
		schema []format.SchemaElement
		want   string // "" means refused
	}{
		{"three-level list", []format.SchemaElement{root, annotate(se("tags", format.Optional, 1), deprecated.List),
			se("list", format.Repeated, 1), leafSE("element", format.Optional)}, "tags[]"},
		{"two-level list of a primitive", []format.SchemaElement{root, annotate(se("tags", format.Optional, 1), deprecated.List),
			leafSE("tag", format.Repeated)}, "tags[]"},
		{"two-level list named array", []format.SchemaElement{root, annotate(se("tags", format.Optional, 1), deprecated.List),
			se("array", format.Repeated, 1), leafSE("v", format.Required)}, "tags[].v"},
		{"bare repeated field", []format.SchemaElement{root, leafSE("tags", format.Repeated)}, "tags[]"},
		{"legacy map with an entry wrapper", []format.SchemaElement{root, annotate(se("m", format.Optional, 1), deprecated.Map),
			annotate(se("key_value", format.Repeated, 2), deprecated.MapKeyValue), leafSE("key", format.Required), leafSE("value", format.Optional)}, "m[].key,m[].value"},
		{"map with an optional key", []format.SchemaElement{root, annotate(se("m", format.Optional, 1), deprecated.Map),
			se("key_value", format.Repeated, 2), leafSE("key", format.Optional), leafSE("value", format.Optional)}, ""},
		{"list whose child does not repeat", []format.SchemaElement{root, annotate(se("tags", format.Optional, 1), deprecated.List),
			leafSE("tag", format.Optional)}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := treePaths(t, c.schema)
			if c.want == "" {
				if err == nil {
					t.Errorf("accepted: %s", got)
				}
				return
			}
			if err != nil || got != c.want {
				t.Errorf("got %q (%v), want %q", got, err, c.want)
			}
		})
	}
	// A list "tags" and a field literally named "tags[]" share a path.
	two := root
	two.NumChildren.V = 2
	if _, err := treePaths(t, []format.SchemaElement{two, leafSE("tags", format.Repeated), leafSE("tags[]", format.Optional)}); err == nil {
		t.Errorf("colliding paths accepted")
	}
}

func TestRepeatedValuesBounded(t *testing.T) {
	type R struct {
		Tags []string `parquet:"tags,list"`
	}
	path := filepath.Join(t.TempDir(), "l.parquet")
	if err := pq.WriteFile(path, []R{{Tags: []string{"a", "b", "c", "d", "e"}}}); err != nil {
		t.Fatal(err)
	}
	old := maxRepeatedValues
	maxRepeatedValues = 4
	defer func() { maxRepeatedValues = old }()
	if s, err := OpenParquet(path); err == nil {
		s.Close()
		t.Errorf("a row group over the element limit was opened")
	}
	maxRepeatedValues = 5
	s, err := OpenParquet(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rows, err := s.Sample(context.Background(), "l", 0); err != nil || len(rows) != 0 {
		t.Errorf("a zero-row sample returned %d rows (%v)", len(rows), err)
	}
}

func TestFlattenByNullStruct(t *testing.T) {
	type C struct {
		Email string `parquet:"email"`
	}
	type R struct {
		Tags    []string `parquet:"tags,list"`
		Contact *C       `parquet:"contact,optional"`
		Blob    []byte   `parquet:"blob,optional"`
	}
	path := filepath.Join(t.TempDir(), "s.parquet")
	if err := pq.WriteFile(path, []R{{Tags: []string{"a"}, Contact: &C{"x@example.test"}, Blob: []byte{0, 0xff}}, {}}); err != nil {
		t.Fatal(err)
	}
	s, err := OpenParquet(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cols := s.FlatColumns()
	if len(cols) != 3 || cols[0].Name != "tags" || !cols[0].JSON || cols[1].Name != "contact.email" || cols[1].Type != "TEXT" || cols[2].Type != "BLOB" {
		t.Fatalf("columns: %+v", cols)
	}
	var rows [][]any
	err = s.Records(context.Background(), 0, func(rec any) error {
		row, err := FlattenBy(rec, cols)
		rows = append(rows, row)
		return err
	})
	if b, _ := rows[0][2].([]byte); string(b) != "\x00\xff" {
		t.Errorf("binary is not bytes in a table row: %#v", rows[0][2])
	}
	if err != nil || len(rows) != 2 || rows[0][0] != `["a"]` || rows[0][1] != "x@example.test" || rows[1][0] != "[]" || rows[1][1] != nil || rows[1][2] != nil {
		t.Errorf("rows: %v (%v)", rows, err)
	}
}
