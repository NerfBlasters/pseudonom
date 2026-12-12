package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// ErrNotObject is returned for a top-level JSON record that is not an object.
var ErrNotObject = errors.New("a record is not a JSON object, so it cannot become a row")

// ErrEmptyKey is returned for an empty object key, which cannot name a column.
var ErrEmptyKey = errors.New("an empty JSON key cannot name a column")

// FlatCell is one column of a flattened JSON record.
type FlatCell struct {
	// Name joins the keys with "."; it matches the path JSON patterns use
	// for every value outside an array.
	Name string
	// Key identifies the keys themselves. Two different Keys can share a
	// Name ({"a.b": 1} and {"a": {"b": 1}}), which a table cannot hold.
	Key   string
	Value any
	Array bool // the value is an array written as JSON text
}

// Flatten calls fn with each column of a JSON record written as a table row.
// Nested object keys are joined with "."; an array is one column holding the
// array as JSON text; scalars become text and null stays nil.
func Flatten(rec any, fn func(FlatCell) error) error {
	obj, ok := rec.(*Object)
	if !ok {
		return ErrNotObject
	}
	return flattenObject(obj, "", "", fn)
}

func flattenObject(obj *Object, prefix, key string, fn func(FlatCell) error) error {
	for i, k := range obj.Keys {
		if k == "" {
			return ErrEmptyKey
		}
		c := FlatCell{Name: k, Key: k}
		if prefix != "" || key != "" {
			c.Name, c.Key = prefix+"."+k, key+"\x00"+k
		}
		var err error
		switch v := obj.Vals[i].(type) {
		case *Object:
			if err := flattenObject(v, c.Name, c.Key, fn); err != nil {
				return err
			}
			continue
		case []any:
			var sb strings.Builder
			w := bufio.NewWriter(&sb)
			if err = EncodeJSON(w, v); err == nil {
				err = w.Flush()
			}
			c.Value, c.Array = sb.String(), true
		case json.Number:
			c.Value = v.String()
		case bool:
			c.Value = "false"
			if v {
				c.Value = "true"
			}
		default:
			c.Value = v
		}
		if err == nil {
			err = fn(c)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// RecordSource is a source read as whole records (JSON-shaped trees) rather
// than rows: a JSON file, or a Parquet file with lists or maps.
type RecordSource interface {
	Source
	Records(ctx context.Context, limit int, fn func(rec any) error) error
}

// AsRecords returns src as a RecordSource when it must be read that way.
func AsRecords(src Source) (RecordSource, bool) {
	switch s := src.(type) {
	case *JSONSource:
		return s, true
	case *ParquetSource:
		return s, s.Nested()
	}
	return nil, false
}
