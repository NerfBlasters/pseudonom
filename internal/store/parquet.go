package store

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

var errParquet = errors.New("invalid, oversized or unsupported Parquet input")
var errStopSample = errors.New("sample complete")

// maxRepeatedValues bounds the list and map elements of one row group.
var maxRepeatedValues int64 = 1 << 22

// sampleLimit bounds the values a sample keeps in memory.
var sampleLimit = 16 << 20

type ParquetSource struct {
	limits  parquetLimits
	handle  *os.File
	file    *pq.File
	name    string
	leaves  []pq.LeafColumn
	current pq.Row // valid only during the synchronous Read callback
	// nested is set when a field repeats (lists, maps); such a file is read
	// as records (see Records). int96 is set for legacy INT96 timestamps.
	// Neither can be rewritten as Parquet.
	nested, int96 bool
	tree          *pnode
}

// OpenParquet opens one local file for repeated synchronous row scans.
func OpenParquet(path string) (*ParquetSource, error) { return openParquet(context.Background(), path) }
func openParquet(ctx context.Context, path string) (s *ParquetSource, err error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errParquet
	}
	f, err := openParquetHandle(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recover() != nil {
			err = errParquet
			s = nil
		}
		if err != nil {
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil || !os.SameFile(info, st) {
		return nil, errParquet
	}
	limits, err := readParquetLimits()
	if err != nil {
		return nil, err
	}
	pf, err := inspectParquet(ctx, f, st.Size(), limits)
	if err != nil {
		return nil, err
	}
	s = &ParquetSource{limits: limits, handle: f, file: pf, name: TableName(path)}
	names := map[string]bool{}
	for _, path := range pf.Schema().Columns() {
		leaf, ok := pf.Schema().Lookup(path...)
		leaf.Path = path
		name := strings.Join(path, ".")
		if leaf.MaxRepetitionLevel != 0 {
			s.nested = true
		}
		if leaf.Node.Type().Kind() == pq.Int96 {
			s.int96 = true
		}
		if lt := leaf.Node.Type().LogicalType(); lt != nil {
			if _, ts := lt.Value.(*format.TimestampType); ts {
				if _, arrow := pf.Lookup("ARROW:schema"); arrow {
					return nil, errors.New("embedded Arrow timestamp timezone metadata is unsupported")
				}
			}
		}
		if !ok || names[name] {
			return nil, errParquet
		}
		names[name] = true
		s.leaves = append(s.leaves, leaf)
	}
	if s.nested {
		if s.tree, err = buildRecordTree(pf.Metadata().Schema); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func inspectParquet(ctx context.Context, f *os.File, size int64, l parquetLimits) (*pq.File, error) {
	if size < 12 {
		return nil, errParquet
	}
	if size > l.fileBytes {
		return nil, errors.New("Parquet source exceeds file size limit")
	}
	maxRows := l.rows
	var head [4]byte
	var tail [8]byte
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return nil, errParquet
	}
	if _, e := f.ReadAt(tail[:], size-8); e != nil {
		return nil, errParquet
	}
	if string(head[:]) == "PARE" || string(tail[4:]) == "PARE" {
		return nil, errors.New("encrypted Parquet is unsupported")
	}
	length := int64(binary.LittleEndian.Uint32(tail[:4]))
	start := size - 8 - length
	if string(head[:]) != "PAR1" || string(tail[4:]) != "PAR1" || start < 4 || length < 1 {
		return nil, errParquet
	}
	if length > 4<<20 {
		return nil, errors.New("Parquet footer exceeds 4 MiB")
	}
	footer := make([]byte, length)
	if _, e := f.ReadAt(footer, start); e != nil {
		return nil, errParquet
	}
	if err := checkParquetThrift(footer); err != nil {
		return nil, err
	}
	var m format.FileMetaData
	if e := thrift.Unmarshal(&thrift.CompactProtocol{}, footer, &m); e != nil {
		return nil, errParquet
	}
	if m.EncryptionAlgorithm.Value != nil || len(m.FooterSigningKeyMetadata) > 0 {
		return nil, errors.New("encrypted Parquet is unsupported")
	}
	if m.NumRows > maxRows {
		return nil, errors.New("Parquet row count exceeds configured maximum")
	}
	if m.NumRows < 0 || len(m.Schema) < 2 {
		return nil, errParquet
	}
	if len(m.Schema) > 257 {
		return nil, errors.New("Parquet schema exceeds 257 elements")
	}
	if len(m.RowGroups) > 4096 {
		return nil, errors.New("Parquet input exceeds 4096 row groups")
	}
	leaves, err := parquetLeaves(m.Schema)
	if err != nil {
		return nil, err
	}
	scratch := make([]byte, 1<<20)
	pageBudget := 65536
	var rows int64
	for _, g := range m.RowGroups {
		if g.NumRows < 0 || g.NumRows > maxRows-rows || len(g.Columns) != len(leaves) {
			return nil, errParquet
		}
		rows += g.NumRows
		var groupBytes, repeatedValues int64
		for i, c := range g.Columns {
			if !validIndex(c.ColumnIndexOffset, c.ColumnIndexLength, start) || !validIndex(c.OffsetIndexOffset, c.OffsetIndexLength, start) {
				return nil, errors.New("invalid Parquet index range")
			}
			d := c.MetaData
			if d.Type != leaves[i].kind || !slices.Equal([]string(d.PathInSchema), leaves[i].path) {
				return nil, errors.New("Parquet column chunk disagrees with schema")
			}
			off := d.DataPageOffset
			if d.DictionaryPageOffset != 0 {
				off = d.DictionaryPageOffset
			}
			if c.FilePath != "" {
				return nil, errors.New("external Parquet chunks are unsupported")
			}
			if c.CryptoMetadata.Value != nil || len(c.EncryptedColumnMetadata) > 0 {
				return nil, errors.New("encrypted Parquet is unsupported")
			}
			if off < 4 || off > start || d.DataPageOffset < off || d.DataPageOffset > start || d.TotalCompressedSize < 0 || d.TotalCompressedSize > start-off || d.TotalUncompressedSize < 0 || (!leaves[i].repeated && d.NumValues != g.NumRows) || (leaves[i].repeated && d.NumValues < g.NumRows) {
				return nil, errParquet
			}
			if d.TotalUncompressedSize > 128<<20 {
				return nil, errors.New("Parquet column chunk exceeds 128 MiB")
			}
			// The reader materializes a whole row, and one row can hold every
			// element of its row group's lists; bound them before reading.
			if leaves[i].repeated {
				if repeatedValues += d.NumValues; repeatedValues > maxRepeatedValues {
					return nil, errors.New("Parquet row group holds too many list or map elements")
				}
			}
			if e := inspectPages(ctx, f, d, off, scratch, &pageBudget, l.pageBytes, leaves[i].repeated); e != nil {
				return nil, e
			}
			groupBytes += d.TotalUncompressedSize
		}
		if groupBytes != g.TotalByteSize {
			return nil, errors.New("Parquet row-group size disagrees with column chunks")
		}
		if groupBytes > 512<<20 {
			return nil, errors.New("Parquet row group exceeds 512 MiB")
		}
	}
	if rows != m.NumRows {
		return nil, errParquet
	}
	pf, e := pq.OpenFile(f, size, pq.FileReadMode(pq.ReadModeSync), boundedParquetCodecs(l.pageBytes), pq.SkipBloomFilters(true), pq.SkipPageIndex(true))
	if e != nil {
		return nil, errParquet
	}
	paths := pf.Schema().Columns()
	if len(paths) != len(leaves) {
		return nil, errParquet
	}
	for i, path := range paths {
		leaf, ok := pf.Schema().Lookup(path...)
		if !ok || !slices.Equal(path, leaves[i].path) {
			return nil, errParquet
		}
		if physical := leaf.Node.Type().PhysicalType(); physical != nil && *physical != leaves[i].kind {
			return nil, errors.New("unsupported Parquet physical/logical type combination")
		}
	}
	return pf, nil
}

func (s *ParquetSource) Kind() string                                 { return "parquet" }
func (s *ParquetSource) Tables(context.Context) ([]string, error)     { return []string{s.name}, nil }
func (s *ParquetSource) Count(context.Context, string) (int64, error) { return s.file.NumRows(), nil }
func (s *ParquetSource) Close() error                                 { return s.handle.Close() }
func (s *ParquetSource) Columns(context.Context, string) ([]Column, error) {
	if s.nested {
		return s.recordColumns(), nil
	}
	cols := make([]Column, len(s.leaves))
	for i, l := range s.leaves {
		cols[i] = Column{Name: strings.Join(l.Path, "."), Type: l.Node.Type().String(), Nullable: l.MaxDefinitionLevel > 0}
	}
	return cols, nil
}
func (s *ParquetSource) Sample(ctx context.Context, t string, n int) ([][]any, error) {
	if s.nested {
		return sampleRecords(ctx, s.recordColumns(), s.Records, n)
	}
	var out [][]any
	var sampleBytes int
	if n <= 0 {
		return out, nil
	}
	err := s.Read(ctx, t, func(row []any) error {
		for _, v := range row {
			switch x := v.(type) {
			case string:
				sampleBytes += len(x)
			case []byte:
				sampleBytes += len(x)
			default:
				sampleBytes += 16
			}
		}
		if sampleBytes > sampleLimit {
			return errStopSample
		}
		out = append(out, row)
		if len(out) >= n {
			return errStopSample
		}
		return nil
	})
	if err == errStopSample {
		err = nil
	}
	return out, err
}
func (s *ParquetSource) Read(ctx context.Context, _ string, fn func([]any) error) (err error) {
	if s.nested {
		return errors.New("a Parquet file with lists or maps is read record by record, not row by row")
	}
	defer func() {
		s.current = nil
		if recover() != nil {
			err = errParquet
		}
	}()
	for _, g := range s.file.RowGroups() {
		if err := s.readGroup(ctx, g, fn); err != nil {
			return err
		}
	}
	return nil
}
func (s *ParquetSource) readGroup(ctx context.Context, g pq.RowGroup, fn func([]any) error) error {
	r := g.Rows()
	defer r.Close()
	var batch [1]pq.Row
	var count int64
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		n, e := r.ReadRows(batch[:])
		if e != nil && e != io.EOF {
			return errParquet
		}
		if n > 0 {
			count++
			if count > g.NumRows() || len(batch[0]) != len(s.leaves) {
				return errParquet
			}
			s.current = batch[0]
			row := make([]any, len(s.leaves))
			rowBytes := 0
			for i, v := range s.current {
				rowBytes += len(v.Bytes()) + 16
				if rowBytes > 16<<20 {
					return errors.New("Parquet row exceeds size limit")
				}
				if v.Column() != i {
					return errParquet
				}
				if v.IsNull() {
					if s.leaves[i].MaxDefinitionLevel == 0 && s.leaves[i].Node.Type().String() != "UNKNOWN" {
						return errParquet
					}
					continue
				}
				t := s.leaves[i].Node.Type()
				switch v.Kind() {
				case pq.ByteArray, pq.FixedLenByteArray:
					b := v.ByteArray()
					if int64(len(b)) > s.limits.valueBytes {
						return errors.New("Parquet value exceeds configured byte limit")
					}
					if t.String() == "STRING" {
						if !utf8.Valid(b) {
							return errParquet
						}
						row[i] = string(b)
					} else {
						row[i] = append([]byte{}, b...)
					}
				case pq.Int32:
					row[i] = int64(v.Int32())
				case pq.Int64:
					row[i] = v.Int64()
				case pq.Boolean:
					row[i] = v.Boolean()
				case pq.Float:
					row[i] = float64(v.Float())
				case pq.Double:
					row[i] = v.Double()
				case pq.Int96:
					ts, ok := int96Time(v.Int96())
					if !ok {
						return errParquet
					}
					row[i] = ts
				default:
					return errParquet
				}
				if lt := t.LogicalType(); lt != nil {
					switch logical := lt.Value.(type) {
					case *format.DateType:
						row[i] = time.Unix(int64(v.Int32())*86400, 0).UTC()
					case *format.TimestampType:
						row[i] = timestampValue(logical, v.Int64())
					}
					if it, ok := lt.Value.(*format.IntType); ok && !it.IsSigned {
						if v.Kind() == pq.Int32 {
							row[i] = strconv.FormatUint(uint64(v.Uint32()), 10)
						} else {
							row[i] = strconv.FormatUint(v.Uint64(), 10)
						}
					}
				}
			}
			if err := fn(row); err != nil {
				return err
			}
		}
		if e == io.EOF {
			break
		}
		if n == 0 {
			return errParquet
		}
	}
	if count != g.NumRows() {
		return errParquet
	}
	return nil
}

func isParquetTemporal(t pq.Type) bool {
	if lt := t.LogicalType(); lt != nil {
		switch lt.Value.(type) {
		case *format.DateType, *format.TimestampType:
			return true
		}
	}
	return false
}
func timestampValue(ts *format.TimestampType, raw int64) time.Time {
	switch ts.Unit.Value.(type) {
	case *format.MilliSeconds:
		return time.UnixMilli(raw).UTC()
	case *format.MicroSeconds:
		return time.UnixMicro(raw).UTC()
	default:
		return time.Unix(0, raw).UTC()
	}
}

type parquetLeaf struct {
	kind     format.Type
	path     []string
	repeated bool // the leaf or an ancestor repeats
}

func parquetLeaves(schema []format.SchemaElement) ([]parquetLeaf, error) {
	var leaves []parquetLeaf
	pos := 0
	var walk func([]string, int, bool) error
	walk = func(parent []string, depth int, repeated bool) error {
		if depth > 16 || pos >= len(schema) {
			return errParquet
		}
		node := schema[pos]
		pos++
		if (depth > 1 && node.Name == "") || len(node.Name) > 256 || !utf8.ValidString(node.Name) || strings.IndexFunc(node.Name, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) }) >= 0 {
			return errParquet
		}
		path := parent
		if depth > 1 {
			if !node.RepetitionType.Valid {
				return errParquet
			}
			switch node.RepetitionType.V {
			case format.Repeated:
				repeated = true
			case format.Required, format.Optional:
			default:
				return errParquet
			}
			path = append(slices.Clone(parent), node.Name)
		}
		if node.Type.Valid {
			if depth == 1 || node.NumChildren.V != 0 || node.Type.V < format.Boolean || node.Type.V > format.FixedLenByteArray || node.TypeLength.V < 0 || node.TypeLength.V > 1<<20 {
				return errParquet
			}
			if node.Type.V == format.Int96 && (node.LogicalType.Value != nil || node.ConvertedType.Valid) {
				return errParquet
			}
			if node.Type.V == format.FixedLenByteArray && node.TypeLength.V < 1 {
				return errParquet
			}
			if node.ConvertedType.Valid {
				legacy := node.ConvertedType.V
				if legacy < deprecated.UTF8 || legacy > deprecated.Json || legacy == deprecated.Map || legacy == deprecated.MapKeyValue || legacy == deprecated.List {
					return errors.New("unsupported legacy Parquet annotation")
				}
			}
			switch t := node.LogicalType.Value.(type) {
			case *format.IntType:
				if t.BitWidth != 8 && t.BitWidth != 16 && t.BitWidth != 32 && t.BitWidth != 64 {
					return errParquet
				}
				if (t.BitWidth == 64 && node.Type.V != format.Int64) || (t.BitWidth != 64 && node.Type.V != format.Int32) {
					return errParquet
				}
			case *format.DateType:
				if node.Type.V != format.Int32 {
					return errParquet
				}
			case *format.TimestampType:
				if node.Type.V != format.Int64 || t.Unit.Value == nil {
					return errParquet
				}
			case *format.StringType, *format.EnumType, *format.JsonType:
				if node.Type.V != format.ByteArray {
					return errParquet
				}
			case *format.DecimalType:
				if t.Scale < 0 || t.Precision < 1 || t.Scale > t.Precision || t.Precision > 76 {
					return errParquet
				}
			case *format.UUIDType:
				if node.Type.V != format.FixedLenByteArray || node.TypeLength.V != 16 {
					return errParquet
				}
			case *format.TimeType:
				if t.Unit.Value == nil {
					return errParquet
				}
				_, ms := t.Unit.Value.(*format.MilliSeconds)
				if (ms && node.Type.V != format.Int32) || (!ms && node.Type.V != format.Int64) {
					return errParquet
				}
			case nil, *format.NullType:
			default:
				return errors.New("unsupported Parquet logical type")
			}
			leaves = append(leaves, parquetLeaf{node.Type.V, path, repeated})
			return nil
		}
		n := int(node.NumChildren.V)
		if n < 1 || n > 256 {
			return errParquet
		}
		// LIST and MAP annotate a group that holds exactly one repeated
		// group or field; the record reader checks the layout.
		switch node.LogicalType.Value.(type) {
		case nil:
		case *format.ListType, *format.MapType:
			if n != 1 || depth == 1 {
				return errors.New("unsupported Parquet list or map layout")
			}
		default:
			return errors.New("unsupported annotated Parquet group")
		}
		if node.ConvertedType.Valid {
			switch node.ConvertedType.V {
			case deprecated.List, deprecated.Map, deprecated.MapKeyValue:
			default:
				return errors.New("unsupported annotated Parquet group")
			}
		}
		for range n {
			if err := walk(path, depth+1, repeated); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(nil, 1, false); err != nil {
		return nil, err
	}
	if pos != len(schema) {
		return nil, errParquet
	}
	return leaves, nil
}

func validIndex(off int64, n int32, end int64) bool {
	if off == 0 && n == 0 {
		return true
	}
	return off >= 4 && off <= end && n > 0 && int64(n) <= end-off
}
