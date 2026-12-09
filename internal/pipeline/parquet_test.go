package pipeline

import (
	"bytes"
	"context"
	"github.com/NerfBlasters/pseudonom/internal/store"
	"github.com/parquet-go/parquet-go/compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/compress/snappy"
	"github.com/parquet-go/parquet-go/compress/zstd"
)

type parquetRecord struct {
	Contact struct {
		Email *string `parquet:"email,optional,dict"`
	} `parquet:"contact"`
	Count uint64 `parquet:"count"`
}

func TestParquetRun(t *testing.T) {
	for _, codec := range []compress.Codec{&snappy.Codec{}, &zstd.Codec{}} {
		t.Run(codec.String(), func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, "records.parquet")
			out := filepath.Join(d, "result.parquet")
			email := "fixture@example.test"
			rows := make([]parquetRecord, 4)
			for i := range rows {
				rows[i].Count = ^uint64(0)
				if i != 1 {
					rows[i].Contact.Email = &email
				}
			}
			if err := pq.WriteFile(src, rows, pq.Compression(codec), pq.KeyValueMetadata("secret", email), pq.MaxRowsPerRowGroup(1)); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src}, Output: config.Endpoint{Type: "parquet", Path: out}, Tables: []config.Table{{Name: "records", Columns: []config.Column{{Name: "contact.email", Pattern: "email"}, {Name: "count", Pattern: "keep"}}}}}
			run := func() error {
				_, err := Run(context.Background(), cfg, Options{Key: []byte("deterministic-test-key")})
				return err
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			got, err := pq.ReadFile[parquetRecord](out)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 4 || got[1].Contact.Email != nil || got[0].Contact.Email == nil || *got[0].Contact.Email == email || *got[0].Contact.Email != *got[3].Contact.Email || got[3].Count != ^uint64(0) {
				t.Fatal("round-trip mismatch")
			}
			f, err := os.Open(out)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			pf, err := pq.OpenFile(f, st.Size())
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := pf.Lookup("secret"); ok || st.Mode().Perm()&0077 != 0 {
				t.Fatal("output metadata or permissions")
			}
			if err := run(); err == nil {
				t.Fatal("existing output accepted")
			}
			cfg.Output.Path = src
			cfg.Output.IfExists = "replace"
			if err := run(); err == nil {
				t.Fatal("input overwrite accepted")
			}
		})
	}
}

func TestParquetTypesAndProjection(t *testing.T) {
	type record struct {
		Day    int32   `parquet:"day,date"`
		Clock  int64   `parquet:"clock,timestamp(microsecond)"`
		Flag   bool    `parquet:"flag"`
		Amount int64   `parquet:"amount,decimal(2:15)"`
		Rate   float32 `parquet:"rate"`
		Blob   []byte  `parquet:"blob"`
		Fixed  [4]byte `parquet:"fixed"`
		Label  string  `parquet:"label"`
	}
	for _, n := range []int{0, 1} {
		dir := t.TempDir()
		src := filepath.Join(dir, "source.parquet")
		dst := filepath.Join(dir, "out.parquet")
		rows := []record{{19753, 1700000000123456, true, -12345, 1.25, bytes.Repeat([]byte{0xff}, 64<<10), [4]byte{1, 2, 3, 4}, strings.Repeat("x", 96<<10)}}[:n]
		if err := pq.WriteFile(src, rows, pq.Compression(&gzip.Codec{}), pq.SkipPageBounds("blob"), pq.SkipPageBounds("label"), pq.DataPageStatistics(false), pq.DeprecatedDataPageStatistics(false)); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src}, Output: config.Endpoint{Type: "parquet", Path: dst, IfExists: "replace"}, Options: config.Options{OnUnknownColumn: "keep"}, Tables: []config.Table{{Name: "source", Columns: []config.Column{{Name: "label", Pattern: "keep"}}}}}
		run := func() error {
			_, err := Run(context.Background(), cfg, Options{Key: []byte("constant-test-key")})
			return err
		}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		got, err := pq.ReadFile[record](dst)
		if err != nil || len(got) != n || (n > 0 && !reflect.DeepEqual(got, rows)) {
			t.Fatal("typed round-trip failed", err)
		}
		cfg.Options.OnUnknownColumn = "drop"
		cfg.Tables[0].Columns = []config.Column{{Name: "day", Pattern: "date"}, {Name: "clock", Pattern: "date"}}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		ps, err := store.OpenParquet(dst)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := ps.Columns(context.Background(), "")
		if len(cols) != 2 || cols[0].Name != "day" || cols[1].Name != "clock" {
			t.Fatal("projected schema")
		}
		sample, e := ps.Sample(context.Background(), "", 1)
		ps.Close()
		if e != nil {
			t.Fatal(e)
		}
		if n > 0 && sample[0][1].(time.Time).Nanosecond() != 123456000 {
			t.Fatal("timestamp precision changed")
		}
	}
}

func TestParquetPreviewChecksFieldType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.parquet")
	if e := pq.WriteFile(path, []struct{ Flag bool }{{true}}); e != nil {
		t.Fatal(e)
	}
	src, e := store.OpenParquet(path)
	if e != nil {
		t.Fatal(e)
	}
	defer src.Close()
	cfg := &config.Config{Tables: []config.Table{{Name: "source", Columns: []config.Column{{Name: "Flag", Pattern: "scramble"}}}}}
	eng, _, e := NewEngine([]byte("preview-fixture-key"), nil)
	if e != nil {
		t.Fatal(e)
	}
	_, e = Sample(context.Background(), src, cfg, eng, 10)
	if e == nil || !strings.Contains(e.Error(), "incompatible") {
		t.Fatalf("unexpected sample result: %v", e)
	}
}
