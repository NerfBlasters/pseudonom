package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
)

// Portable returns the Parquet file as an ordinary Source, for writing to an
// output that is not Parquet. Read yields values every other output already
// understands: exact decimal strings, canonical UUID text, times of day as
// text, and SQL-style column types. The Parquet-to-Parquet path keeps using
// the physical values of ParquetSource itself.
func (s *ParquetSource) Portable() (Source, error) {
	p := &portableParquet{ParquetSource: s, conv: make([]portableLeaf, len(s.leaves))}
	for i, l := range s.leaves {
		t := l.Node.Type()
		if ct := t.ConvertedType(); ct != nil && *ct == deprecated.Decimal {
			if lt := t.LogicalType(); lt == nil || !isDecimal(lt.Value) {
				return nil, fmt.Errorf("column %s: a decimal without a DECIMAL logical type cannot be converted exactly", strings.Join(l.Path, "."))
			}
		}
		p.conv[i] = portableOf(t)
	}
	return p, nil
}

type portableParquet struct {
	*ParquetSource
	conv []portableLeaf
}

type portableLeaf struct {
	sqlType string
	kind    int
	scale   int32
	prec    int32
	unit    int64 // nanoseconds per unit, for times of day
}

const (
	pvAsIs = iota
	pvDecimal
	pvUUID
	pvText
	pvTime
	pvUnsigned
	pvDate
	pvTimestamp
)

// portableOf decides how a leaf's values are presented. Legacy files carry
// only a ConvertedType; the cases the reader accepts are mapped here too.
func portableOf(t pq.Type) portableLeaf {
	if lt := t.LogicalType(); lt != nil && lt.Value != nil {
		switch v := lt.Value.(type) {
		case *format.StringType, *format.EnumType:
			return portableLeaf{sqlType: "TEXT", kind: pvText}
		case *format.JsonType:
			return portableLeaf{sqlType: "JSON", kind: pvText}
		case *format.DecimalType:
			return portableLeaf{sqlType: fmt.Sprintf("DECIMAL(%d,%d)", v.Precision, v.Scale), kind: pvDecimal, scale: v.Scale, prec: v.Precision}
		case *format.UUIDType:
			return portableLeaf{sqlType: "UUID", kind: pvUUID}
		case *format.DateType:
			return portableLeaf{sqlType: "DATE", kind: pvDate}
		case *format.TimestampType:
			if v.IsAdjustedToUTC {
				return portableLeaf{sqlType: "TIMESTAMPTZ", kind: pvTimestamp, unit: unitNanos(v.Unit)}
			}
			return portableLeaf{sqlType: NaiveTimestamp, kind: pvTimestamp, unit: unitNanos(v.Unit)}
		case *format.TimeType:
			return portableLeaf{sqlType: "TIME", kind: pvTime, unit: unitNanos(v.Unit)}
		case *format.IntType:
			if !v.IsSigned {
				if v.BitWidth == 64 {
					return portableLeaf{sqlType: "NUMERIC(20,0)", kind: pvUnsigned}
				}
				return portableLeaf{sqlType: "BIGINT", kind: pvUnsigned}
			}
			if v.BitWidth <= 16 {
				return portableLeaf{sqlType: "SMALLINT"}
			}
			if v.BitWidth == 32 {
				return portableLeaf{sqlType: "INTEGER"}
			}
			return portableLeaf{sqlType: "BIGINT"}
		case *format.NullType:
			return portableLeaf{sqlType: "TEXT"}
		}
	}
	if ct := t.ConvertedType(); ct != nil {
		switch *ct {
		case deprecated.UTF8, deprecated.Enum:
			return portableLeaf{sqlType: "TEXT", kind: pvText}
		case deprecated.Json:
			return portableLeaf{sqlType: "JSON", kind: pvText}
		case deprecated.Date:
			return portableLeaf{sqlType: "DATE", kind: pvDate}
		case deprecated.TimestampMillis:
			return portableLeaf{sqlType: "TIMESTAMPTZ", kind: pvTimestamp, unit: int64(time.Millisecond)}
		case deprecated.TimestampMicros:
			return portableLeaf{sqlType: "TIMESTAMPTZ", kind: pvTimestamp, unit: int64(time.Microsecond)}
		case deprecated.TimeMillis:
			return portableLeaf{sqlType: "TIME", kind: pvTime, unit: int64(time.Millisecond)}
		case deprecated.TimeMicros:
			return portableLeaf{sqlType: "TIME", kind: pvTime, unit: int64(time.Microsecond)}
		case deprecated.Uint64:
			return portableLeaf{sqlType: "NUMERIC(20,0)", kind: pvUnsigned}
		case deprecated.Uint8, deprecated.Uint16, deprecated.Uint32:
			return portableLeaf{sqlType: "BIGINT", kind: pvUnsigned}
		}
	}
	switch t.Kind() {
	case pq.Int96:
		return portableLeaf{sqlType: NaiveTimestamp, kind: pvTimestamp}
	case pq.Boolean:
		return portableLeaf{sqlType: "BOOLEAN"}
	case pq.Int32:
		return portableLeaf{sqlType: "INTEGER"}
	case pq.Int64:
		return portableLeaf{sqlType: "BIGINT"}
	case pq.Float:
		return portableLeaf{sqlType: "REAL"}
	case pq.Double:
		return portableLeaf{sqlType: "DOUBLE"}
	}
	return portableLeaf{sqlType: "BLOB"}
}

func isDecimal(v any) bool { _, ok := v.(*format.DecimalType); return ok }

// NaiveTimestamp is the column type of a timestamp that records a wall-clock
// time with no time zone. File outputs write it without a zone designator.
const NaiveTimestamp = "TIMESTAMP WITHOUT TIME ZONE"

func unitNanos(u format.TimeUnit) int64 {
	switch u.Value.(type) {
	case *format.MilliSeconds:
		return int64(time.Millisecond)
	case *format.MicroSeconds:
		return int64(time.Microsecond)
	}
	return 1
}

func (p *portableParquet) Kind() string { return "parquet" }

func (p *portableParquet) Columns(ctx context.Context, t string) ([]Column, error) {
	cols, err := p.ParquetSource.Columns(ctx, t)
	if err != nil {
		return nil, err
	}
	for i := range cols {
		cols[i].Type = p.conv[i].sqlType
	}
	return cols, nil
}

func (p *portableParquet) Read(ctx context.Context, t string, fn func([]any) error) error {
	return p.ParquetSource.Read(ctx, t, func(row []any) error {
		for i, v := range row {
			if v == nil {
				continue
			}
			pv, err := p.conv[i].value(v)
			if err != nil {
				// Name the column, never the value.
				return fmt.Errorf("column %s: %w", strings.Join(p.leaves[i].Path, "."), err)
			}
			row[i] = pv
		}
		return fn(row)
	})
}

func (p *portableParquet) Sample(ctx context.Context, t string, n int) ([][]any, error) {
	var out [][]any
	if n <= 0 {
		return out, nil
	}
	size := 0
	err := p.Read(ctx, t, func(row []any) error {
		for _, v := range row {
			switch x := v.(type) {
			case string:
				size += len(x)
			case []byte:
				size += len(x)
			case json.Number:
				size += len(x)
			default:
				size += 16
			}
		}
		if size > sampleLimit {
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

var errPortable = errors.New("value does not match its Parquet type")

func (l portableLeaf) value(v any) (any, error) {
	switch l.kind {
	case pvDecimal:
		var n big.Int
		switch x := v.(type) {
		case int64:
			n.SetInt64(x)
		case []byte:
			x = trimSignExtension(x)
			// 32 bytes hold every value of the widest decimal the reader
			// accepts (precision 76); more cannot be in range.
			if len(x) == 0 || len(x) > 32 {
				return nil, errPortable
			}
			signedBigEndian(&n, x)
		default:
			return nil, errPortable
		}
		if l.prec < 1 || l.prec > 76 || new(big.Int).Abs(&n).Cmp(pow10(l.prec)) >= 0 {
			return nil, errPortable
		}
		return decimalText(&n, l.scale), nil
	case pvUUID:
		b, ok := v.([]byte)
		if !ok || len(b) != 16 {
			return nil, errPortable
		}
		h := hex.EncodeToString(b)
		return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
	case pvText:
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			if !utf8.Valid(x) {
				return nil, errPortable
			}
			return string(x), nil
		}
		return nil, errPortable
	case pvTime:
		raw, ok := v.(int64)
		if !ok || raw < 0 || raw > math.MaxInt64/l.unit {
			return nil, errPortable
		}
		d := raw * l.unit
		if d >= int64(24*time.Hour) {
			return nil, errPortable
		}
		return time.Unix(0, d).UTC().Format("15:04:05.999999999"), nil
	case pvDate, pvTimestamp:
		// The reader converts annotated values itself; a legacy file whose
		// only annotation is a ConvertedType arrives as the raw integer.
		switch x := v.(type) {
		case time.Time:
			return x, nil
		case int64:
			if l.kind == pvDate {
				return time.Unix(x*86400, 0).UTC(), nil
			}
			switch l.unit {
			case int64(time.Millisecond):
				return time.UnixMilli(x).UTC(), nil
			case int64(time.Microsecond):
				return time.UnixMicro(x).UTC(), nil
			}
			return time.Unix(0, x).UTC(), nil
		}
		return nil, errPortable
	case pvUnsigned:
		switch x := v.(type) {
		case string:
			u, err := strconv.ParseUint(x, 10, 64)
			if err != nil {
				return nil, errPortable
			}
			if u <= math.MaxInt64 {
				return int64(u), nil
			}
			// Exact, and a number in JSON output; SQL outputs bind it as text.
			return json.Number(x), nil
		case int64:
			// A legacy UINT_32 annotation read as a signed 32-bit value.
			return int64(uint32(x)), nil
		}
		return nil, errPortable
	}
	return v, nil
}

// trimSignExtension drops leading bytes that only repeat the sign.
func trimSignExtension(b []byte) []byte {
	for len(b) > 1 && ((b[0] == 0 && b[1]&0x80 == 0) || (b[0] == 0xff && b[1]&0x80 != 0)) {
		b = b[1:]
	}
	return b
}

func pow10(p int32) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p)), nil) }

// signedBigEndian sets n from a two's-complement big-endian integer.
func signedBigEndian(n *big.Int, b []byte) {
	n.SetBytes(b)
	if len(b) > 0 && b[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b))*8))
	}
}

// decimalText writes an unscaled integer and a scale as an exact decimal.
func decimalText(n *big.Int, scale int32) string {
	s := new(big.Int).Abs(n).String()
	if scale > 0 {
		if len(s) <= int(scale) {
			s = strings.Repeat("0", int(scale)-len(s)+1) + s
		}
		s = s[:len(s)-int(scale)] + "." + s[len(s)-int(scale):]
	}
	if n.Sign() < 0 {
		s = "-" + s
	}
	return s
}
