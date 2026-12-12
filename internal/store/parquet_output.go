package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

var errParquetType = errors.New("transformation is incompatible with the Parquet field type")

// ErrParquetNotRewritable refuses Parquet to Parquet for files the rewriter
// cannot reproduce exactly.
var ErrParquetNotRewritable = errors.New("a Parquet file with lists, maps or INT96 timestamps can be written to any other output, but not rewritten as Parquet")

// Rewrite processes one source row per callback. Kept values retain their
// original Parquet representation, including definition levels and float bits.
func (s *ParquetSource) Rewrite(ctx context.Context, path string, replace, dry bool, patterns []string, apply func([]any) []any) (err error) {
	defer func() {
		if recover() != nil {
			err = errParquet
		}
	}()
	if s.nested || s.int96 {
		return ErrParquetNotRewritable
	}
	if len(patterns) != len(s.leaves) {
		return errors.New("Parquet column projection is unsupported")
	}
	var emit []int
	keep := map[string]bool{}
	for i, p := range patterns {
		if p == OmitParquetField {
			continue
		}
		emit = append(emit, i)
		keep[strings.Join(s.leaves[i].Path, ".")] = true
		if err := s.CheckParquetValue(i, p, nil); err != nil {
			return err
		}
	}
	schema := s.file.Schema()
	if len(emit) == 0 {
		return errors.New("every Parquet field would be dropped")
	}
	if len(emit) != len(patterns) {
		schema = pq.NewSchema(schema.Name(), projectedRoot{schema, projectParquetFields(schema, "", keep)})
	}
	var w *pq.Writer
	var temp *os.File
	if !dry {
		info, e := os.Lstat(path)
		if e == nil {
			src, e := s.handle.Stat()
			if e != nil {
				return e
			}
			if !replace || !info.Mode().IsRegular() || os.SameFile(src, info) {
				return errors.New("Parquet output conflicts with an existing file")
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		temp, err = os.CreateTemp(filepath.Dir(path), ".pseudonom-parquet-*")
		if err != nil {
			return err
		}
		defer os.Remove(temp.Name())
		defer temp.Close()
		options := []pq.WriterOption{schema, pq.MaxRowsPerRowGroup(parquetRowsPerGroup(s.file.NumRows(), len(emit))), pq.DictionaryMaxBytes(1 << 20)}
		for _, i := range emit {
			l := s.leaves[i]
			options = append(options, pq.SkipPageBounds(l.Path...), pq.SkipPageStatistics(l.Path...))
		}
		w = pq.NewWriter(&parquetOutputFile{file: temp, remaining: s.limits.fileBytes}, options...)
	}
	var groupBytes int
	err = s.Read(ctx, s.name, func(row []any) error {
		out, e := applyParquetRow(row, apply)
		if e != nil {
			return e
		}
		if len(out) != len(emit) {
			return errParquetType
		}
		values := make(pq.Row, len(emit))
		for dest, x := range out {
			i := emit[dest]
			v := s.current[i]
			if patterns[i] != "keep" && !v.IsNull() {
				l := s.leaves[i]
				def := v.DefinitionLevel()
				if x == nil {
					v = pq.NullValue()
					def--
				} else {
					var e error
					v, e = encodeParquetValue(l.Node.Type(), x, s.limits.valueBytes)
					if e != nil {
						return parquetFieldError(l, patterns[i])
					}
				}
				v = v.Level(0, def, i)
			}
			values[dest] = v.Level(0, v.DefinitionLevel(), dest)
			groupBytes += len(v.Bytes()) + 16
		}
		if w != nil {
			if _, e := w.WriteRows([]pq.Row{values}); e != nil {
				return errors.New("Parquet output write failed")
			}
			if groupBytes >= 8<<20 {
				groupBytes = 0
				if e := w.Flush(); e != nil {
					return errors.New("Parquet output flush failed")
				}
			}
		} else {
			groupBytes = 0
		}
		return nil
	})
	if err != nil || dry {
		return err
	}
	if e := w.Close(); e != nil {
		return errors.New("Parquet finalization failed")
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = validateParquetOutput(ctx, temp, w, schema, s.file.NumRows()); err != nil {
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if replace {
		err = os.Rename(temp.Name(), path)
	} else if err = os.Link(temp.Name(), path); err == nil {
		if err = os.Remove(temp.Name()); err != nil {
			return errors.New("Parquet output published but temporary link cleanup failed")
		}
	}
	if err != nil {
		return err
	}
	if err = syncParquetDirectory(filepath.Dir(path)); err != nil {
		return errors.New("Parquet output published but directory sync failed")
	}
	return nil
}

func encodeParquetValue(t pq.Type, x any, valueLimit int64) (pq.Value, error) {
	if date, ok := x.(time.Time); ok {
		if t.Kind() == pq.Int32 {
			days := date.Unix() / 86400
			if days < math.MinInt32 || days > math.MaxInt32 {
				return pq.Value{}, errParquetType
			}
			return pq.Int32Value(int32(days)), nil
		}
		ts := t.LogicalType().Value.(*format.TimestampType)
		var raw int64
		switch ts.Unit.Value.(type) {
		case *format.MilliSeconds:
			raw = date.UnixMilli()
		case *format.MicroSeconds:
			raw = date.UnixMicro()
		case *format.NanoSeconds:
			raw = date.UnixNano()
		default:
			return pq.Value{}, errParquetType
		}
		if !timestampValue(ts, raw).Equal(date) {
			return pq.Value{}, errParquetType
		}
		return pq.Int64Value(raw), nil
	}
	if t.String() == "STRING" {
		v, ok := x.(string)
		if !ok || int64(len(v)) > valueLimit || !utf8.ValidString(v) {
			return pq.Value{}, errParquetType
		}
		return pq.ByteArrayValue([]byte(v)), nil
	}
	width := 64
	if t.Kind() == pq.Int32 {
		width = 32
	}
	signed := true
	if lt := t.LogicalType(); lt != nil {
		it, ok := lt.Value.(*format.IntType)
		if !ok {
			return pq.Value{}, errParquetType
		}
		width = int(it.BitWidth)
		signed = it.IsSigned
	}
	var bits uint64
	if signed {
		n, e := strconv.ParseInt(Text(x), 10, width)
		if e != nil {
			return pq.Value{}, errParquetType
		}
		bits = uint64(n)
	} else {
		n, e := strconv.ParseUint(Text(x), 10, width)
		if e != nil {
			return pq.Value{}, errParquetType
		}
		bits = n
	}
	if t.Kind() == pq.Int32 {
		return pq.Int32Value(int32(bits)), nil
	}
	return pq.Int64Value(int64(bits)), nil
}

// OmitParquetField marks a leaf excluded by the pipeline projection.
const OmitParquetField = "$omit"

type projectedRoot struct {
	pq.Node
	children []pq.Field
}

func (n projectedRoot) Fields() []pq.Field { return n.children }

type projectedField struct {
	pq.Field
	children []pq.Field
}

func (n projectedField) Fields() []pq.Field { return n.children }

func projectParquetFields(n pq.Node, prefix string, keep map[string]bool) []pq.Field {
	var fields []pq.Field
	for _, f := range n.Fields() {
		path := prefix + f.Name()
		if f.Leaf() {
			if keep[path] {
				fields = append(fields, f)
			}
			continue
		}
		children := projectParquetFields(f, path+".", keep)
		if len(children) > 0 {
			fields = append(fields, projectedField{f, children})
		}
	}
	return fields
}

type parquetOutputFile struct {
	file      *os.File
	remaining int64
}

func (f *parquetOutputFile) Write(p []byte) (int, error) {
	if int64(len(p)) > f.remaining {
		return 0, errors.New("Parquet output exceeds file size limit")
	}
	n, e := f.file.Write(p)
	f.remaining -= int64(n)
	return n, e
}

func parquetFieldError(l pq.LeafColumn, pattern string) error {
	return fmt.Errorf("field %q (%s), pattern %q: %w", strings.Join(l.Path, "."), l.Node.Type(), pattern, errParquetType)
}

func applyParquetRow(row []any, apply func([]any) []any) (out []any, err error) {
	defer func() {
		if recover() != nil {
			out = nil
			err = errors.New("Parquet transformation failed")
		}
	}()
	return apply(row), nil
}

// CheckParquetValue checks a configured operation and, when supplied, its
// result. Sample previews use the same type and range checks as a full run.
func (s *ParquetSource) CheckParquetValue(index int, pattern string, result any) error {
	l := s.leaves[index]
	t := l.Node.Type()
	switch pattern {
	case "keep", OmitParquetField:
		return nil
	case "null":
		if !l.Node.Optional() {
			return parquetFieldError(l, pattern)
		}
		return nil
	}
	allowed := t.String() == "STRING" || (isParquetTemporal(t) && (pattern == "date" || pattern == "date_of_birth"))
	if !allowed && (t.Kind() == pq.Int32 || t.Kind() == pq.Int64) {
		logical := t.LogicalType()
		if logical == nil {
			allowed = true
		} else {
			_, allowed = logical.Value.(*format.IntType)
		}
	}
	if !allowed {
		return parquetFieldError(l, pattern)
	}
	if result != nil {
		if _, e := encodeParquetValue(t, result, s.limits.valueBytes); e != nil {
			return parquetFieldError(l, pattern)
		}
	}
	return nil
}
