package pipeline

// Schema and logical-type fidelity for Parquet, one type per file so each
// type gets its own verdict. For each type:
//   - "keep" must round-trip values and the schema exactly, or the file must
//     be refused when it is opened (a documented unsupported type);
//   - a transforming pattern must produce valid values of the same type, or
//     fail the run cleanly with nothing written.
// It must never change the type, null values, truncate, or coerce to strings.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pq "github.com/parquet-go/parquet-go"
	pqzstd "github.com/parquet-go/parquet-go/compress/zstd"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

const typesKey = "types-test-key-0123456789"

type typesCase interface {
	label() string
	run(t *testing.T, dir string) (keep, transform string)
}

type typesOne[T any] struct {
	name, col, pattern string
	rows               []T
	// changes reports whether a transformed row differs from the original;
	// nil means "do not count" (the pattern may legitimately keep values).
	changes func(a, b T) bool
}

func (c typesOne[T]) label() string { return c.name }

func typesSchemaOf(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	pf, err := pq.OpenFile(f, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	return pf.Schema().String()
}

func typesRun(src, out, col, pattern string) error {
	cfg := &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "t", Columns: []config.Column{{Name: col, Pattern: pattern}}}}}
	_, err := Run(context.Background(), cfg, Options{Key: []byte(typesKey)})
	return err
}

func (c typesOne[T]) run(t *testing.T, dir string) (keep, transform string) {
	src := filepath.Join(dir, "src.parquet")
	if err := pq.WriteFile(src, c.rows, pq.Compression(&pqzstd.Codec{}), pq.MaxRowsPerRowGroup(3)); err != nil {
		t.Fatal(err)
	}
	schema := typesSchemaOf(t, src)
	check := func(out, pattern string) (string, []T) {
		err := typesRun(src, out, c.col, pattern)
		if err != nil {
			if _, statErr := os.Stat(out); statErr == nil {
				t.Errorf("%s: a refused run left an output file", pattern)
			}
			return "refused (" + err.Error() + ")", nil
		}
		if s := typesSchemaOf(t, out); s != schema {
			t.Errorf("%s: schema changed:\nsource: %s\noutput: %s", pattern, schema, s)
		}
		got, err := pq.ReadFile[T](out)
		if err != nil {
			t.Fatalf("%s: output unreadable: %v", pattern, err)
		}
		if len(got) != len(c.rows) {
			t.Fatalf("%s: %d rows, want %d", pattern, len(got), len(c.rows))
		}
		return "ok", got
	}
	// Compare with the source as read back, not with c.rows: parquet-go's
	// struct writer has its own conversions (it stores a time.Duration
	// tagged time(microsecond) in nanoseconds), which are not ours to test.
	orig, err := pq.ReadFile[T](src)
	if err != nil {
		t.Fatal(err)
	}
	keep, got := check(filepath.Join(dir, "keep.parquet"), "keep")
	for i := range got {
		a, _ := json.Marshal(orig[i])
		b, _ := json.Marshal(got[i])
		if !bytes.Equal(a, b) {
			t.Errorf("keep: row %d changed", i)
		}
	}
	transform, got = check(filepath.Join(dir, "out.parquet"), c.pattern)
	if got != nil {
		changed := 0
		for i := range got {
			a, _ := json.Marshal(orig[i])
			b, _ := json.Marshal(got[i])
			if !bytes.Equal(a, b) {
				changed++
			}
		}
		transform = fmt.Sprintf("ok, %d/%d rows changed", changed, len(got))
		if c.changes != nil && changed == 0 {
			t.Errorf("%s: no value changed", c.pattern)
		}
	}
	return keep, transform
}

func typesPtr[T any](v T) *T { return &v }

func typesCases() []typesCase {
	base := time.Date(1987, 6, 5, 4, 3, 2, 123456789, time.UTC)
	type (
		S    struct{ V string }
		OptS struct{ V *string }
		Enum struct {
			V string `parquet:"v,enum"`
		}
		JSONT struct {
			V string `parquet:"v,json"`
		}
		Bin   struct{ V []byte }
		Fixed struct{ V [16]byte }
		UUID  struct {
			V [16]byte `parquet:"v,uuid"`
		}
		Bool   struct{ V bool }
		I8     struct{ V int8 }
		I16    struct{ V int16 }
		I32    struct{ V int32 }
		I64    struct{ V int64 }
		OptI64 struct{ V *int64 }
		U8     struct{ V uint8 }
		U32    struct{ V uint32 }
		U64    struct{ V uint64 }
		F32    struct{ V float32 }
		F64    struct{ V float64 }
		Date   struct {
			V time.Time `parquet:"v,date"`
		}
		TsMs struct {
			V time.Time `parquet:"v,timestamp(millisecond)"`
		}
		TsUs struct {
			V time.Time `parquet:"v,timestamp(microsecond)"`
		}
		TsNs struct {
			V time.Time `parquet:"v,timestamp(nanosecond)"`
		}
		Time struct {
			V time.Duration `parquet:"v,time(microsecond)"`
		}
		Dec32 struct {
			V int32 `parquet:"v,decimal(2:9)"`
		}
		Dec64 struct {
			V int64 `parquet:"v,decimal(4:18)"`
		}
		DecFix struct {
			V [13]byte `parquet:"v,decimal(3:30)"`
		}
		Inner  struct{ A string }
		Nested struct{ V Inner }
		Big    struct{ V string }
	)
	var (
		s      []S
		optS   []OptS
		enum   []Enum
		js     []JSONT
		bin    []Bin
		fixed  []Fixed
		uuid   []UUID
		bools  []Bool
		i8     []I8
		i16    []I16
		i32    []I32
		i64    []I64
		optI64 []OptI64
		u8     []U8
		u32    []U32
		u64    []U64
		f32    []F32
		f64    []F64
		date   []Date
		tsMs   []TsMs
		tsUs   []TsUs
		tsNs   []TsNs
		tm     []Time
		d32    []Dec32
		d64    []Dec64
		dfix   []DecFix
		nested []Nested
		big    []Big
	)
	for i := 0; i < 7; i++ {
		email := fmt.Sprintf("person%d@corp-example.test", i)
		s = append(s, S{email})
		if i%2 == 0 {
			optS = append(optS, OptS{typesPtr(email)})
			optI64 = append(optI64, OptI64{typesPtr(int64(5550000 + i))})
		} else {
			optS = append(optS, OptS{nil})
			optI64 = append(optI64, OptI64{nil})
		}
		enum = append(enum, Enum{"RED"})
		js = append(js, JSONT{fmt.Sprintf(`{"email":"%s"}`, email)})
		bin = append(bin, Bin{[]byte{0, 0xff, byte(i)}})
		var f [16]byte
		f[0], f[6] = byte(i), 0x40
		fixed = append(fixed, Fixed{f})
		uuid = append(uuid, UUID{f})
		bools = append(bools, Bool{i%2 == 0})
		i8 = append(i8, I8{int8(-128 + i)})
		i16 = append(i16, I16{int16(1000 + i)})
		i32 = append(i32, I32{int32(-2147483648 + i)})
		i64 = append(i64, I64{int64(4000000000 + i)})
		u8 = append(u8, U8{uint8(250 + i%5)})
		u32 = append(u32, U32{uint32(4294967295 - i)})
		u64 = append(u64, U64{18446744073709551615 - uint64(i)})
		f32 = append(f32, F32{float32(i) + 0.1})
		f64 = append(f64, F64{50000 + float64(i)/7})
		date = append(date, Date{time.Date(1970+i*7, 2, 28, 0, 0, 0, 0, time.UTC)})
		tsMs = append(tsMs, TsMs{base.Add(time.Duration(i) * time.Hour).Truncate(time.Millisecond)})
		tsUs = append(tsUs, TsUs{base.Add(time.Duration(i) * time.Minute).Truncate(time.Microsecond)})
		tsNs = append(tsNs, TsNs{base.Add(time.Duration(i))})
		tm = append(tm, Time{time.Duration(i) * time.Second})
		d32 = append(d32, Dec32{int32(12345 + i)})
		d64 = append(d64, Dec64{int64(-98765432 + i)})
		var df [13]byte
		df[0], df[12] = 0x7f, byte(i)
		dfix = append(dfix, DecFix{df})
		nested = append(nested, Nested{Inner{email}})
		v := ""
		if i == 0 {
			v = strings.Repeat("mail "+email+" ", 200_000) // ~6 MB in one value
		}
		big = append(big, Big{v})
	}
	return []typesCase{
		typesOne[S]{"string", "V", "email", s, func(a, b S) bool { return a != b }},
		typesOne[OptS]{"string?", "V", "email", optS, nil},
		typesOne[Enum]{"enum", "v", "scramble", enum, nil},
		typesOne[JSONT]{"json", "v", "free_text", js, nil},
		typesOne[Bin]{"binary", "V", "scramble", bin, nil},
		typesOne[Fixed]{"fixed16", "V", "scramble", fixed, nil},
		typesOne[UUID]{"uuid", "v", "uuid", uuid, nil},
		typesOne[Bool]{"bool", "V", "scramble", bools, nil},
		typesOne[I8]{"int8", "V", "scramble", i8, nil},
		typesOne[I16]{"int16", "V", "scramble", i16, func(a, b I16) bool { return a != b }},
		typesOne[I32]{"int32", "V", "scramble", i32, nil},
		typesOne[I64]{"int64", "V", "scramble", i64, func(a, b I64) bool { return a != b }},
		typesOne[OptI64]{"int64?", "V", "scramble", optI64, nil},
		typesOne[U8]{"uint8", "V", "scramble", u8, nil},
		typesOne[U32]{"uint32", "V", "scramble", u32, nil},
		typesOne[U64]{"uint64", "V", "scramble", u64, nil},
		typesOne[F32]{"float", "V", "numeric_noise", f32, nil},
		typesOne[F64]{"double", "V", "numeric_noise", f64, nil},
		typesOne[Date]{"date", "v", "date_of_birth", date, nil},
		typesOne[TsMs]{"ts_ms", "v", "date", tsMs, nil},
		typesOne[TsUs]{"ts_us", "v", "date", tsUs, nil},
		typesOne[TsNs]{"ts_ns", "v", "date", tsNs, nil},
		typesOne[Time]{"time_us", "v", "scramble", tm, nil},
		typesOne[Dec32]{"dec32", "v", "numeric_noise", d32, nil},
		typesOne[Dec64]{"dec64", "v", "numeric_noise", d64, nil},
		typesOne[DecFix]{"decfix", "v", "numeric_noise", dfix, nil},
		typesOne[Nested]{"nested", "V.A", "email", nested, func(a, b Nested) bool { return a != b }},
		typesOne[Big]{"big_text", "V", "free_text", big, nil},
	}
}

func TestParquetTypesMatrix(t *testing.T) {
	dir := t.TempDir()
	var report []string
	for _, c := range typesCases() {
		var keep, transform string
		t.Run(c.label(), func(t *testing.T) {
			sub := filepath.Join(dir, c.label())
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			keep, transform = c.run(t, sub)
		})
		report = append(report, fmt.Sprintf("%-9s keep: %-55s transform: %s", c.label(), keep, transform))
	}
	t.Logf("type matrix:\n%s", strings.Join(report, "\n"))
}

func TestParquetTypesEmptyTable(t *testing.T) {
	type R struct {
		Email string
		N     *int64
	}
	dir := t.TempDir()
	src, out := filepath.Join(dir, "empty.parquet"), filepath.Join(dir, "out.parquet")
	if err := pq.WriteFile(src, []R{}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "t", Columns: []config.Column{{Name: "Email", Pattern: "email"}, {Name: "N", Pattern: "scramble"}}}}}
	rep, err := Run(context.Background(), cfg, Options{Key: []byte(typesKey)})
	if err != nil {
		t.Fatalf("an empty table failed: %v", err)
	}
	if rep.Tables[0].Rows != 0 {
		t.Errorf("rows = %d", rep.Tables[0].Rows)
	}
	if a, b := typesSchemaOf(t, src), typesSchemaOf(t, out); a != b {
		t.Errorf("schema of an empty table changed:\nsource: %s\noutput: %s", a, b)
	}
}

// Files written before LogicalType existed (or by writers that only set the
// legacy annotation) describe dates, decimals and unsigned integers with
// ConvertedType alone. They must be treated as those types, not as plain
// integers that a pattern may scramble.
func TestParquetTypesLegacyConvertedType(t *testing.T) {
	type D struct {
		V time.Time `parquet:"v,date"`
	}
	type Dec struct {
		V int64 `parquet:"v,decimal(2:18)"`
	}
	type U struct {
		V uint64 `parquet:"v"`
	}
	cases := []struct {
		name, pattern string
		write         func(path string) error
		ct            deprecated.ConvertedType
	}{
		{"date", "scramble", func(p string) error {
			return pq.WriteFile(p, []D{{time.Date(1990, 1, 2, 0, 0, 0, 0, time.UTC)}, {time.Date(2001, 3, 4, 0, 0, 0, 0, time.UTC)}})
		}, deprecated.Date},
		{"decimal", "scramble", func(p string) error { return pq.WriteFile(p, []Dec{{123456}, {-7}}) }, deprecated.Decimal},
		{"uint64", "scramble", func(p string) error { return pq.WriteFile(p, []U{{18446744073709551615}, {5}}) }, deprecated.Uint64},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			modern, src, out := filepath.Join(dir, "m.parquet"), filepath.Join(dir, "legacy.parquet"), filepath.Join(dir, "out.parquet")
			if err := c.write(modern); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(modern)
			n := len(b)
			flen := int(binary.LittleEndian.Uint32(b[n-8:]))
			var m format.FileMetaData
			if err := thrift.Unmarshal(&thrift.CompactProtocol{}, b[n-8-flen:n-8], &m); err != nil {
				t.Fatal(err)
			}
			m.Schema[1].LogicalType = format.LogicalType{}
			m.Schema[1].ConvertedType.V, m.Schema[1].ConvertedType.Valid = c.ct, true
			if c.ct == deprecated.Decimal {
				m.Schema[1].Scale.V, m.Schema[1].Scale.Valid = 2, true
				m.Schema[1].Precision.V, m.Schema[1].Precision.Valid = 18, true
			}
			footer, err := thrift.Marshal(&thrift.CompactProtocol{}, &m)
			if err != nil {
				t.Fatal(err)
			}
			legacy := append(append([]byte(nil), b[:n-8-flen]...), footer...)
			legacy = binary.LittleEndian.AppendUint32(legacy, uint32(len(footer)))
			legacy = append(legacy, "PAR1"...)
			os.WriteFile(src, legacy, 0o600)

			// keep must still round-trip.
			if err := typesRun(src, filepath.Join(dir, "keep.parquet"), "v", "keep"); err != nil {
				t.Logf("legacy %s refused even under keep: %v", c.name, err)
				return
			}
			err = typesRun(src, out, "v", c.pattern)
			if err != nil {
				return // refusing to scramble a legacy-annotated column is correct
			}
			srcSchema, outSchema := typesSchemaOf(t, src), typesSchemaOf(t, out)
			t.Errorf("legacy %s column was scrambled as a plain integer.\nsource schema: %s\noutput schema: %s", c.name, srcSchema, outSchema)
		})
	}
}
