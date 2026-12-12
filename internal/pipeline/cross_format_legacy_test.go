package pipeline

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

// legacyParquet rewrites a one-column file so that the column's only
// annotation is the pre-LogicalType ConvertedType.
func legacyParquet(t *testing.T, modern, out string, ct deprecated.ConvertedType) {
	t.Helper()
	b, err := os.ReadFile(modern)
	if err != nil {
		t.Fatal(err)
	}
	n := len(b)
	flen := int(binary.LittleEndian.Uint32(b[n-8:]))
	var m format.FileMetaData
	if err := thrift.Unmarshal(&thrift.CompactProtocol{}, b[n-8-flen:n-8], &m); err != nil {
		t.Fatal(err)
	}
	m.Schema[1].LogicalType = format.LogicalType{}
	m.Schema[1].ConvertedType.V, m.Schema[1].ConvertedType.Valid = ct, true
	if ct == deprecated.Decimal {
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
	if err := os.WriteFile(out, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyParquetToCSV(t *testing.T) {
	type D struct {
		V time.Time `parquet:"v,date"`
	}
	type TS struct {
		V int64 `parquet:"v,timestamp(millisecond)"`
	}
	type U struct {
		V uint64 `parquet:"v"`
	}
	type Dec struct {
		V int64 `parquet:"v,decimal(2:18)"`
	}
	at := time.Date(2020, 5, 6, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		write func(string) error
		ct    deprecated.ConvertedType
		want  string // "" means the run must be refused
	}{
		{"date", func(p string) error { return pq.WriteFile(p, []D{{at}}) }, deprecated.Date, "2020-05-06"},
		{"timestamp", func(p string) error { return pq.WriteFile(p, []TS{{at.UnixMilli()}}) }, deprecated.TimestampMillis, "2020-05-06T00:00:00Z"},
		{"uint64", func(p string) error { return pq.WriteFile(p, []U{{^uint64(0)}}) }, deprecated.Uint64, "18446744073709551615"},
		{"decimal", func(p string) error { return pq.WriteFile(p, []Dec{{123456}}) }, deprecated.Decimal, "1234.56"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := t.TempDir()
			modern, src, out := filepath.Join(d, "m.parquet"), filepath.Join(d, "legacy.parquet"), filepath.Join(d, "out.csv")
			if err := c.write(modern); err != nil {
				t.Fatal(err)
			}
			legacyParquet(t, modern, src, c.ct)
			cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
				Output: config.Endpoint{Type: "csv", Path: out}, Tables: []config.Table{{Name: "legacy", Columns: cols("v", "keep")}}}
			_, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")})
			if c.want == "" {
				if err == nil {
					b, _ := os.ReadFile(out)
					t.Fatalf("an inexact conversion was accepted: %q", b)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(out)
			if got := strings.TrimSpace(strings.TrimPrefix(string(b), "v\n")); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
