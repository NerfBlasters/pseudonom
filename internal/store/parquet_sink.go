package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pq "github.com/parquet-go/parquet-go"
)

// ParquetSink publishes one validated file per completed table.
type ParquetSink struct {
	Multi                         bool
	path, policy, source          string
	overrides, patterns           map[string]string
	limits                        parquetLimits
	targets                       map[string]bool
	ctx                           context.Context
	target                        string
	file                          *os.File
	writer                        *pq.Writer
	schema                        *pq.Schema
	fields                        []sinkField
	rows, buffered                int64
	groupRows, groupLimit, groups int64
}

func NewParquetSink(path, ifExists, sourceKind string) (*ParquetSink, error) {
	if ifExists != "" && ifExists != "fail" && ifExists != "replace" {
		return nil, errors.New("Parquet output supports fail or replace")
	}
	l, e := readParquetLimits()
	if e != nil {
		return nil, e
	}
	return &ParquetSink{path: path, policy: ifExists, source: sourceKind, limits: l, targets: map[string]bool{}}, nil
}

func (s *ParquetSink) SetColumnOptions(overrides, patterns map[string]string) {
	s.overrides, s.patterns = overrides, patterns
}
func (s *ParquetSink) TargetPath(table string) string {
	f := FileSink{Path: s.path, Kind: "parquet", Multi: s.Multi}
	return f.TargetPath(table)
}

type sinkField struct {
	node                pq.Node
	name, pattern, kind string
	sqlite              bool
	precision, scale    int
}

var decimalDecl = regexp.MustCompile(`^(?:decimal|numeric)\s*\(\s*([0-9]+)(?:\s*,\s*([0-9]+))?\s*\)$`)
var typeWidth = regexp.MustCompile(`\(\d+\)`)

func parquetSinkField(c Column, source, override string) (sinkField, error) {
	typ := strings.ToLower(strings.TrimSpace(c.Type))
	untyped := source == "csv" || source == "json" || source == "jsonl"
	if untyped {
		typ = "string"
	}
	if override != "" {
		typ = strings.ToLower(strings.TrimSpace(override))
	}
	f := sinkField{name: c.Name, kind: typ, sqlite: source == "sqlite"}
	base := strings.TrimSpace(typeWidth.ReplaceAllString(typ, ""))
	unsigned := strings.HasPrefix(base, "unsigned ") || strings.HasSuffix(base, " unsigned")
	base = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(base, "unsigned "), " unsigned"))
	switch base {
	case "int8", "tinyint", "int16", "int2", "smallint", "int32", "integer", "int", "mediumint", "int4", "bigint", "int64", "uint64", "uint32", "uint16", "uint8":
		bits := 32
		switch base {
		case "tinyint", "uint8":
			bits = 8
		case "int8":
			if source == "postgres" && override == "" {
				bits = 64
			} else {
				bits = 8
			}
		case "int16", "int2", "smallint", "uint16":
			bits = 16
		case "bigint", "int64", "uint64":
			bits = 64
		}
		if source == "sqlite" && override == "" {
			bits = 64
		}
		unsigned = unsigned || strings.HasPrefix(base, "uint") || (source == "mssql" && base == "tinyint")
		f.kind = "integer"
		f.node = pq.Int(bits)
		if unsigned {
			f.node = pq.Uint(bits)
		}
	case "bool", "boolean", "bit":
		f.kind = "bool"
		if source == "mysql" && base == "bit" {
			f.kind = "mysql-bit"
		}
		f.node = pq.Leaf(pq.BooleanType)
	case "float", "real", "float4", "float8", "double", "double precision":
		f.kind = "float"
		f.node = pq.Leaf(pq.DoubleType)
		if base == "float4" || (base == "real" && source != "sqlite") || (base == "float" && source == "mysql") {
			f.node = pq.Leaf(pq.FloatType)
		}
	case "json", "jsonb":
		f.kind = "json"
		f.node = pq.JSON()
	case "binary", "varbinary", "varbinary(max)", "bytea", "blob", "tinyblob", "mediumblob", "longblob", "image", "rowversion":
		f.kind = "binary"
		if source == "mssql" && base == "rowversion" {
			f.kind = "rowversion"
		}
		f.node = pq.Leaf(pq.ByteArrayType)
	case "uuid", "uniqueidentifier":
		f.kind = "uuid"
		f.node = pq.UUID()
	case "date":
		f.kind = "date"
		f.node = pq.Date()
	case "time", "time without time zone":
		f.kind = "time"
		f.node = pq.TimeAdjusted(pq.Nanosecond, false)
	case "timestamp", "datetime", "datetime2", "datetimeoffset", "timestamp with time zone", "timestamp without time zone", "timestamptz", "timestamp_ms_utc", "timestamp_us_utc", "timestamp_ns_utc", "timestamp_us_local", "timestamp_ns_local":
		if source == "mssql" && base == "timestamp" {
			f.kind = "rowversion"
			f.node = pq.Leaf(pq.ByteArrayType)
			break
		}
		adjusted := base == "datetimeoffset" || base == "timestamp with time zone" || base == "timestamptz" || strings.HasSuffix(base, "_utc")
		f.kind = "local"
		if adjusted {
			f.kind = "instant"
		}
		unit := pq.Microsecond
		if typ == "datetime2(7)" || typ == "datetimeoffset(7)" || base == "timestamp_ns_local" || base == "timestamp_ns_utc" {
			unit = pq.Nanosecond
		}
		if base == "timestamp_ms_utc" {
			unit = pq.Millisecond
		}
		f.node = pq.TimestampAdjusted(unit, adjusted)
	case "decimal", "numeric":
		if (typ == "decimal" || typ == "numeric") && override == "" {
			f.node = pq.String()
			f.kind = "string"
			break
		}
		fallthrough
	default:
		if strings.HasPrefix(typ, "decimal") || strings.HasPrefix(typ, "numeric") {
			m := decimalDecl.FindStringSubmatch(typ)
			if m == nil {
				return f, errors.New("decimal requires explicit precision and scale")
			}
			p, _ := strconv.Atoi(m[1])
			s, _ := strconv.Atoi(m[2])
			if p < 1 || p > 76 || s < 0 || s > p {
				return f, errors.New("unsupported decimal precision or scale")
			}
			f.kind = "decimal"
			f.precision, f.scale = p, s
			width := (new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p)), nil).BitLen() + 1 + 7) / 8
			f.node = pq.Decimal(s, p, pq.FixedLenByteArrayType(width))
		} else {
			if override != "" && typ != "string" {
				return f, errors.New("unknown Parquet type override")
			}
			f.kind = "string"
			f.node = pq.String()
		}
	}
	if c.Nullable || untyped {
		f.node = pq.Optional(f.node)
	}
	return f, nil
}

// The Parquet writer may panic on a schema it cannot represent. Do not expose
// library diagnostics, which may contain input data, or publish a partial file.
func (s *ParquetSink) guard(err *error) {
	if recover() != nil {
		s.Close()
		*err = errors.New("unsupported Parquet output schema or value")
	}
}

func (s *ParquetSink) Begin(ctx context.Context, table string, cols []Column, _ []string) (err error) {
	defer s.guard(&err)
	if s.file != nil {
		return errors.New("previous Parquet table is open")
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	if len(cols) < 1 || len(cols) > 256 {
		return errors.New("Parquet output requires 1 to 256 columns")
	}
	group := pq.Group{}
	fields := make([]pq.Field, 0, len(cols))
	s.fields = nil
	s.groupLimit = parquetRowsPerGroup(s.limits.rows, len(cols))
	opts := []pq.WriterOption{pq.MaxRowsPerRowGroup(s.groupLimit)}
	for _, c := range cols {
		name := c.Name
		if name == "" || len(name) > 256 || !utf8.ValidString(name) || strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) }) >= 0 || group[name] != nil {
			return errors.New("invalid or duplicate Parquet column name")
		}
		f, e := parquetSinkField(c, s.source, s.overrides[name])
		if e != nil {
			return fmt.Errorf("column %q: %w", name, e)
		}
		f.pattern = s.patterns[name]
		if f.pattern == "" {
			f.pattern = "keep"
		}
		s.fields = append(s.fields, f)
		group[name] = f.node
		fields = append(fields, pq.Group{name: f.node}.Fields()[0])
		opts = append(opts, pq.SkipPageBounds(name), pq.SkipPageStatistics(name))
	}
	s.schema = pq.NewSchema("record", projectedRoot{group, fields})
	s.target = s.TargetPath(table)
	if s.targets[s.target] {
		return errors.New("duplicate Parquet output path")
	}
	st, e := os.Lstat(s.target)
	if e == nil && (s.policy != "replace" || !st.Mode().IsRegular()) {
		return errors.New("Parquet output conflicts with an existing file")
	}
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	if err = os.MkdirAll(filepath.Dir(s.target), 0700); err != nil {
		return err
	}
	s.file, err = os.CreateTemp(filepath.Dir(s.target), ".pseudonom-parquet-*")
	if err != nil {
		return err
	}
	s.writer = pq.NewWriter(&parquetOutputFile{s.file, s.limits.fileBytes}, append(opts, s.schema)...)
	s.rows, s.buffered, s.groupRows, s.groups = 0, 0, 0, 0
	s.ctx = ctx
	return nil
}

func exactDecimal(f sinkField, raw string) (pq.Value, error) {
	neg := strings.HasPrefix(raw, "-")
	if neg || strings.HasPrefix(raw, "+") {
		raw = raw[1:]
	}
	var exponent int64
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		var err error
		exponent, err = strconv.ParseInt(raw[i+1:], 10, 32)
		if err != nil {
			return pq.Value{}, errParquetType
		}
		raw = raw[:i]
	}
	whole, frac, _ := strings.Cut(raw, ".")
	if len(whole)+len(frac) == 0 {
		return pq.Value{}, errParquetType
	}
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return pq.Value{}, errParquetType
			}
		}
	}
	// Remove insignificant zeros before applying the exponent. Validate the
	// scaled width first so even a huge exponent only uses precision-sized math.
	digits := strings.TrimLeft(whole+frac, "0")
	significant := strings.TrimRight(digits, "0")
	n := new(big.Int)
	if significant != "" {
		shift := int64(f.scale) - int64(len(frac)) + exponent + int64(len(digits)-len(significant))
		if shift < 0 || shift+int64(len(significant)) > int64(f.precision) {
			return pq.Value{}, errParquetType
		}
		n.SetString(significant+strings.Repeat("0", int(shift)), 10)
	}
	width := f.node.Type().Length()
	if neg && n.Sign() != 0 {
		n.Sub(new(big.Int).Lsh(big.NewInt(1), uint(width*8)), n)
	}
	return pq.FixedLenByteArrayValue(n.FillBytes(make([]byte, width))), nil
}

func (f sinkField) temporal(v any, raw string) (pq.Value, error) {
	t, ok := v.(time.Time)
	if !ok {
		var layouts []string
		switch f.kind {
		case "date":
			layouts = []string{"2006-01-02"}
		case "time":
			layouts = []string{"15:04:05"}
		case "local":
			layouts = []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05"}
			if f.sqlite {
				layouts = append(layouts, time.RFC3339Nano, "2006-01-02 15:04:05Z07:00")
			}
		default:
			layouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05Z07:00"}
		}
		// time.Parse accepts more than nine fractional digits by truncating them.
		if at := strings.IndexAny(raw, ".,"); at >= 0 {
			rest := strings.TrimLeft(raw[at+1:], "0123456789")
			if len(raw)-at-1-len(rest) > 9 {
				return pq.Value{}, errParquetType
			}
		}
		for _, layout := range layouts {
			var e error
			t, e = time.Parse(layout, raw)
			if e == nil {
				ok = true
				break
			}
		}
		if !ok {
			return pq.Value{}, errParquetType
		}
	}
	if f.sqlite && f.kind == "local" {
		t = t.UTC()
	}
	if f.kind != "instant" {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	}
	switch f.kind {
	case "date":
		if t.Hour() != 0 || t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
			return pq.Value{}, errParquetType
		}
	case "time":
		return pq.Int64Value(int64(t.Hour()*3600+t.Minute()*60+t.Second())*1e9 + int64(t.Nanosecond())), nil
	}
	return encodeParquetValue(f.node.Type(), t, 0)
}

func (f sinkField) value(v any, limit int64) (pq.Value, error) {
	if v == nil {
		if f.node.Optional() {
			return pq.NullValue(), nil
		}
		return pq.Value{}, errParquetType
	}
	var raw string
	switch x := v.(type) {
	case string:
		raw = x
	case []byte:
		if int64(len(x)) > limit {
			return pq.Value{}, errParquetType
		}
		if f.kind == "binary" {
			return pq.ByteArrayValue(x), nil
		}
		raw = string(x)
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, time.Time, json.Number:
		raw = Text(v)
	default:
		return pq.Value{}, errParquetType
	}
	if int64(len(raw)) > limit {
		return pq.Value{}, errParquetType
	}
	switch f.kind {
	case "rowversion":
		switch v.(type) {
		case string, []byte:
			if len(raw) == 8 {
				return pq.ByteArrayValue([]byte(raw)), nil
			}
		}
	case "mysql-bit":
		if raw == "\x00" || raw == "\x01" {
			return pq.BooleanValue(raw == "\x01"), nil
		}
		// The driver returns packed bits. ASCII digits are themselves bit patterns.
		return pq.Value{}, errParquetType
	case "bool":
		b, e := strconv.ParseBool(raw)
		if e == nil {
			return pq.BooleanValue(b), nil
		}
	case "integer":
		return encodeParquetValue(f.node.Type(), raw, limit)
	case "float":
		bits := 64
		if f.node.Type().Kind() == pq.Float {
			bits = 32
		}
		n, e := strconv.ParseFloat(raw, bits)
		if e == nil {
			if bits == 32 {
				return pq.FloatValue(float32(n)), nil
			}
			return pq.DoubleValue(n), nil
		}
	case "decimal":
		switch v.(type) {
		case float32, float64:
			// SQLite NUMERIC affinity can return a REAL. Its shortest decimal
			// spelling round-trips to exactly the stored binary float.
			if !f.sqlite {
				return pq.Value{}, errParquetType
			}
		}
		return exactDecimal(f, raw)
	case "uuid":
		if len(raw) == 36 && raw[8] == '-' && raw[13] == '-' && raw[18] == '-' && raw[23] == '-' {
			b, e := hex.DecodeString(strings.ReplaceAll(raw, "-", ""))
			if e == nil && len(b) == 16 {
				return pq.FixedLenByteArrayValue(b), nil
			}
		}
	case "local", "instant", "date", "time":
		return f.temporal(v, raw)
	case "string", "json":
		if utf8.ValidString(raw) && (f.kind != "json" || json.Valid([]byte(raw))) {
			return pq.ByteArrayValue([]byte(raw)), nil
		}
	}
	return pq.Value{}, errParquetType
}

func (s *ParquetSink) Write(row []any) (err error) {
	defer s.guard(&err)
	if s.file == nil {
		return errors.New("Parquet table is not open")
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	if e := s.ctx.Err(); e != nil {
		return e
	}
	if len(row) != len(s.fields) || s.rows >= s.limits.rows {
		return errors.New("Parquet output row width or row limit exceeded")
	}
	values := make(pq.Row, len(row))
	var size int64
	for i, f := range s.fields {
		v, e := f.value(row[i], s.limits.valueBytes)
		if e != nil {
			return fmt.Errorf("column %q, pattern %q: value does not fit Parquet type %s", f.name, f.pattern, f.node.Type())
		}
		def := 0
		if f.node.Optional() && !v.IsNull() {
			def = 1
		}
		values[i] = v.Level(0, def, i)
		size += int64(len(v.Bytes())) + 16
		if size > s.limits.pageBytes {
			return errors.New("Parquet output row exceeds byte limit")
		}
	}
	// Bound buffered data before appending the next row, and cap the number
	// of column chunks whose metadata the writer retains until finalization.
	if s.groupRows > 0 && (s.groupRows >= s.groupLimit || s.buffered+size > min(8<<20, s.limits.pageBytes)) {
		if e := s.writer.Flush(); e != nil {
			return errors.New("Parquet flush failed")
		}
		s.groups++
		s.groupRows, s.buffered = 0, 0
	}
	if s.groups >= 4096 || (s.groups+1)*int64(len(values)) > 65536 {
		return errors.New("Parquet output exceeds row group or column chunk limit")
	}
	if _, e := s.writer.WriteRows([]pq.Row{values}); e != nil {
		return errors.New("Parquet output write failed")
	}
	s.rows++
	s.groupRows++
	s.buffered += size
	return nil
}

func (s *ParquetSink) End() (err error) {
	defer s.guard(&err)
	if s.file == nil {
		return errors.New("Parquet table is not open")
	}
	defer s.Close()
	if e := s.ctx.Err(); e != nil {
		return e
	}
	if e := s.writer.Close(); e != nil {
		return errors.New("Parquet finalization failed")
	}
	if e := s.file.Sync(); e != nil {
		return e
	}
	if e := validateParquetOutput(s.ctx, s.file, s.writer, s.schema, s.rows); e != nil {
		return e
	}
	tmp := s.file.Name()
	if e := s.file.Close(); e != nil {
		return e
	}
	if e := s.ctx.Err(); e != nil {
		return e
	}
	if s.policy == "replace" {
		err = os.Rename(tmp, s.target)
	} else {
		err = os.Link(tmp, s.target)
	}
	if err != nil {
		return err
	}
	s.targets[s.target] = true
	if s.policy != "replace" {
		if e := os.Remove(tmp); e != nil {
			return errors.New("Parquet published but temporary link cleanup failed")
		}
	}
	s.file = nil
	s.writer = nil
	return syncParquetDirectory(filepath.Dir(s.target))
}

func (s *ParquetSink) Close() error {
	if s.file == nil {
		return nil
	}
	name := s.file.Name()
	s.file.Close()
	s.file = nil
	s.writer = nil
	if e := os.Remove(name); e != nil && !os.IsNotExist(e) {
		return e
	}
	return nil
}
