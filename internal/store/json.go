package store

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Object is a JSON object that remembers the order of its keys, so a
// sanitized document has the same layout as the original.
type Object struct {
	Keys []string
	Vals []any
}

// Get returns the value of a key.
func (o *Object) Get(key string) (any, bool) {
	for i, k := range o.Keys {
		if k == key {
			return o.Vals[i], true
		}
	}
	return nil, false
}

func ambiguousRecordKey(key string) bool {
	return key == "" || strings.Contains(key, ".") || strings.Contains(key, "[]")
}

// DecodeJSON reads one JSON value. Objects become *Object, arrays []any,
// numbers json.Number (so they are written back digit for digit).
func DecodeJSON(dec *json.Decoder) (any, error) {
	return decodeDepth(dec, 0)
}

// maxJSONDepth bounds nesting: each level is a stack frame, and a file of
// nothing but "[" would otherwise exhaust the stack and crash the process.
const maxJSONDepth = 512

func decodeDepth(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	value, err := decodeFrom(dec, tok, depth)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return value, err
}

func decodeFrom(dec *json.Decoder, tok json.Token, depth int) (any, error) {
	d, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	if depth >= maxJSONDepth {
		return nil, fmt.Errorf("JSON is nested more than %d levels deep", maxJSONDepth)
	}
	switch d {
	case '{':
		obj := &Object{}
		seen := make(map[string]struct{})
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key := kt.(string)
			if ambiguousRecordKey(key) {
				return nil, fmt.Errorf("JSON object key is empty or contains a reserved path marker")
			}
			if _, duplicate := seen[key]; duplicate {
				return nil, fmt.Errorf("duplicate JSON object key")
			}
			seen[key] = struct{}{}
			v, err := decodeDepth(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj.Keys = append(obj.Keys, key)
			obj.Vals = append(obj.Vals, v)
		}
		_, err := dec.Token()
		return obj, err
	case '[':
		arr := []any{}
		for dec.More() {
			v, err := decodeDepth(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		_, err := dec.Token()
		return arr, err
	}
	return nil, fmt.Errorf("unexpected %q in JSON", d)
}

func writeJSONString(w *bufio.Writer, s string) error {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	_, err := w.WriteString(strings.TrimSuffix(sb.String(), "\n"))
	return err
}

// EncodeJSON writes a value produced by DecodeJSON, compactly.
func EncodeJSON(w *bufio.Writer, v any) error {
	switch t := v.(type) {
	case *Object:
		w.WriteByte('{')
		for i, k := range t.Keys {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := writeJSONString(w, k); err != nil {
				return err
			}
			w.WriteByte(':')
			if err := EncodeJSON(w, t.Vals[i]); err != nil {
				return err
			}
		}
		return w.WriteByte('}')
	case []any:
		w.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := EncodeJSON(w, e); err != nil {
				return err
			}
		}
		return w.WriteByte(']')
	case string:
		return writeJSONString(w, t)
	case json.Number:
		_, err := w.WriteString(t.String())
		return err
	case nil:
		_, err := w.WriteString("null")
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// JSONSource is a file holding either one JSON array of records or a stream
// of records (JSON Lines). Its "columns" are the paths of the leaf values,
// written like "customer.email" and "orders[].ship_to.zip".
type JSONSource struct {
	path string
	// Array is true when the file is one top-level array.
	Array bool
}

// OpenJSON opens a JSON or JSON Lines file.
func OpenJSON(path string) (*JSONSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	for {
		c, _, err := br.ReadRune()
		if err != nil {
			return nil, fmt.Errorf("%s is empty", filepath.Base(path))
		}
		if c == ' ' || c == '\n' || c == '\r' || c == '\t' || c == '\ufeff' {
			continue
		}
		return &JSONSource{path: path, Array: c == '['}, nil
	}
}

func (s *JSONSource) Kind() string { return "json" }
func (s *JSONSource) Close() error { return nil }

func (s *JSONSource) Tables(context.Context) ([]string, error) {
	return []string{TableName(s.path)}, nil
}

func (s *JSONSource) Count(context.Context, string) (int64, error) { return -1, nil }

// Records calls fn with each top-level record. limit 0 means all of them.
func (s *JSONSource) Records(ctx context.Context, limit int, fn func(rec any) error) error {
	f, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	if b, _ := br.Peek(3); string(b) == "\ufeff" {
		br.Discard(3)
	}
	dec := json.NewDecoder(br)
	dec.UseNumber()
	if s.Array {
		if _, err := dec.Token(); err != nil {
			return err
		}
	}
	for n := 0; limit <= 0 || n < limit; n++ {
		if s.Array && !dec.More() {
			if limit > 0 {
				return nil
			}
			// A full pass must see the closing bracket and then the end of
			// the file: a truncated array or a second document is an error.
			if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
				return fmt.Errorf("the JSON array is not closed")
			}
			if _, err := dec.Token(); err != io.EOF {
				return fmt.Errorf("there is more data after the JSON array")
			}
			return nil
		}
		rec, err := DecodeJSON(dec)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("record %d: %w", n+1, err)
		}
		if n%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		switch rec.(type) {
		case *Object, []any:
		default:
			return fmt.Errorf("record %d: scalar JSON records have no configurable field path", n+1)
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}

// Leaves calls fn with the path and value of every scalar in a record.
func Leaves(v any, path string, fn func(path string, v any)) {
	switch t := v.(type) {
	case *Object:
		for i, k := range t.Keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			Leaves(t.Vals[i], p, fn)
		}
	case []any:
		for _, e := range t {
			Leaves(e, path+"[]", fn)
		}
	default:
		fn(path, v)
	}
}

const jsonScan = 500 // records examined to discover paths

func (s *JSONSource) paths(ctx context.Context) ([]string, map[string]string, error) {
	var order []string
	types := map[string]string{}
	err := s.Records(ctx, jsonScan, func(rec any) error {
		Leaves(rec, "", func(p string, v any) {
			if p == "" {
				return
			}
			kind := "null"
			switch v.(type) {
			case string:
				kind = "string"
			case json.Number:
				kind = "number"
			case bool:
				kind = "boolean"
			}
			old, seen := types[p]
			if !seen {
				order = append(order, p)
			}
			if !seen || old == "null" {
				types[p] = kind
			}
		})
		return nil
	})
	return order, types, err
}

func (s *JSONSource) Columns(ctx context.Context, _ string) ([]Column, error) {
	order, types, err := s.paths(ctx)
	if err != nil {
		return nil, err
	}
	cols := make([]Column, len(order))
	for i, p := range order {
		cols[i] = Column{Name: p, Type: types[p], Nullable: true}
	}
	return cols, nil
}

// Sample returns, for each of the first n records, the first value found at
// each path. It exists for display; Records is what a run uses.
func (s *JSONSource) Sample(ctx context.Context, table string, n int) ([][]any, error) {
	cols, err := s.Columns(ctx, table)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[c.Name] = i
	}
	var out [][]any
	err = s.Records(ctx, n, func(rec any) error {
		row := make([]any, len(cols))
		Leaves(rec, "", func(p string, v any) {
			if i, ok := idx[p]; ok && row[i] == nil {
				if num, isNum := v.(json.Number); isNum {
					v = num.String()
				}
				row[i] = v
			}
		})
		out = append(out, row)
		return nil
	})
	return out, err
}

func (s *JSONSource) Read(context.Context, string, func([]any) error) error {
	return fmt.Errorf("a JSON source is read record by record, not row by row")
}
