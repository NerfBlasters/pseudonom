package store

import (
	"context"
	pq "github.com/parquet-go/parquet-go"
	"os"
	"path/filepath"
	"testing"
)

func TestParquetOutputGroupBudget(t *testing.T) {
	// Deliberately use a small flush interval on ordinary rows to cross the
	// source admission limit without a multi-million-row CI fixture.
	type record struct{ ID int64 }
	schema := pq.SchemaOf(record{})
	path := filepath.Join(t.TempDir(), "groups.parquet")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := pq.NewWriter(f, schema, pq.MaxRowsPerRowGroup(1))
	for i := range 4097 {
		if err := w.Write(record{int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	if err = validateParquetOutput(context.Background(), f, w, schema, 4097); err != nil {
		t.Fatal(err)
	}
	if s, e := OpenParquet(path); e == nil {
		s.Close()
		t.Fatal("external source count limit bypassed")
	}
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte{0xff}, st.Size()-9); err != nil {
		t.Fatal(err)
	}
	if e := validateParquetOutput(context.Background(), f, w, schema, 4097); e == nil {
		t.Fatal("damaged footer accepted")
	}
	if limit := parquetRowsPerGroup(8500000, 1); (8500000+limit-1)/limit > 4096 {
		t.Fatal("row group target too small")
	}
}

func TestParquetConfiguredAdmissionLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.parquet")
	if err := pq.WriteFile(path, []struct{ Text string }{{"synthetic test text"}}); err != nil {
		t.Fatal(err)
	}
	baseline, err := OpenParquet(path)
	if err != nil {
		t.Fatal(err)
	}
	baseline.Close()
	for _, name := range []string{"PSEUDONOM_PARQUET_MAX_FILE_BYTES", "PSEUDONOM_PARQUET_MAX_PAGE_BYTES", "PSEUDONOM_PARQUET_MAX_VALUE_BYTES"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "1")
			src, err := OpenParquet(path)
			if err == nil {
				defer src.Close()
				err = src.Read(context.Background(), "", func([]any) error { return nil })
			}
			if err == nil {
				t.Error("configured limit ignored")
			}
			t.Setenv(name, "900000000000")
			if _, err := readParquetLimits(); err == nil {
				t.Error("hard ceiling ignored")
			}
		})
	}
}

func TestParquetPublicationConflictAndPanic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "input.parquet")
	dst := filepath.Join(dir, "output.parquet")
	if err := pq.WriteFile(src, []struct{ ID int64 }{{17}}); err != nil {
		t.Fatal(err)
	}
	write := func(path string, apply func([]any) []any) error {
		s, e := OpenParquet(src)
		if e != nil {
			return e
		}
		defer s.Close()
		return s.Rewrite(context.Background(), path, false, false, []string{"keep"}, apply)
	}
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() { <-start; errs <- write(dst, func(row []any) []any { return row }) }()
	}
	close(start)
	first, second := <-errs, <-errs
	if (first == nil) == (second == nil) {
		t.Fatalf("expected exactly one successful publication: %v, %v", first, second)
	}
	got, e := pq.ReadFile[struct{ ID int64 }](dst)
	if e != nil || len(got) != 1 || got[0].ID != 17 {
		t.Fatal("invalid published output")
	}
	failed := filepath.Join(dir, "failed.parquet")
	err := write(failed, func([]any) []any { panic("fixture-canary") })
	if err == nil || err.Error() != "Parquet transformation failed" {
		t.Fatal("unexpected transform diagnostic")
	}
	if _, e := os.Stat(failed); !os.IsNotExist(e) {
		t.Fatal("failed output published")
	}
	leftovers, e := filepath.Glob(filepath.Join(dir, ".pseudonom-parquet-*"))
	if e != nil || len(leftovers) != 0 {
		t.Fatal("temporary output remains")
	}
}
