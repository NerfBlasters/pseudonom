package pipeline

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/store"
	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
)

type nItem struct {
	SKU   string  `parquet:"sku"`
	Email *string `parquet:"email,optional"`
}

type nRow struct {
	ID      int64             `parquet:"id"`
	Tags    []string          `parquet:"tags,list"`
	Items   []nItem           `parquet:"items,list"`
	Attrs   map[string]string `parquet:"attrs"`
	Contact struct {
		Email string `parquet:"email"`
	} `parquet:"contact"`
	Plain []int64 `parquet:"plain"`
}

func nParquet(t *testing.T, path string) {
	t.Helper()
	email := xEmail
	rows := []nRow{
		{ID: 1, Tags: []string{"red", xEmail}, Items: []nItem{{SKU: "A-1", Email: &email}, {SKU: "B-2"}},
			Attrs: map[string]string{"owner": xEmail}, Plain: []int64{3, 4}},
		{ID: 2}, // empty lists and map
	}
	rows[0].Contact.Email = xEmail
	rows[1].Contact.Email = "second.canary@larkmoor.test"
	if err := pq.WriteFile(path, rows, pq.MaxRowsPerRowGroup(1)); err != nil {
		t.Fatal(err)
	}
}

func nCols() []config.Column {
	return cols("id", "keep", "tags[]", "email", "items[].sku", "keep", "items[].email", "email",
		"attrs[].key", "keep", "attrs[].value", "email", "contact.email", "email", "plain[]", "keep")
}

func TestNestedParquetColumns(t *testing.T) {
	src := filepath.Join(t.TempDir(), "n.parquet")
	nParquet(t, src)
	s, err := store.OpenParquet(src)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cs, err := s.Columns(context.Background(), "n")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, ","); got != "id,tags[],items[].sku,items[].email,attrs[].key,attrs[].value,contact.email,plain[]" {
		t.Errorf("paths: %s", got)
	}
	rows, err := s.Sample(context.Background(), "n", 5)
	if err != nil || len(rows) != 2 {
		t.Errorf("sample: %d rows, %v", len(rows), err)
	}
}

func TestNestedParquetToJSONL(t *testing.T) {
	d := t.TempDir()
	src, out := filepath.Join(d, "n.parquet"), filepath.Join(d, "n.jsonl")
	nParquet(t, src)
	xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "jsonl", Path: out}, Tables: []config.Table{{Name: "n", Columns: nCols()}}})
	xNoCanary(t, out, xEmail, "second.canary")
	b, _ := os.ReadFile(out)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("records: %d", len(lines))
	}
	var r1, r2 struct {
		ID    json.Number `json:"id"`
		Tags  []string    `json:"tags"`
		Items []struct {
			SKU   string  `json:"sku"`
			Email *string `json:"email"`
		} `json:"items"`
		Attrs []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"attrs"`
		Contact struct {
			Email string `json:"email"`
		} `json:"contact"`
		Plain []json.Number `json:"plain"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil {
		t.Fatal(err)
	}
	if r1.ID != "1" || len(r1.Tags) != 2 || r1.Tags[0] == "red" || !strings.Contains(r1.Tags[1], "@") ||
		len(r1.Items) != 2 || r1.Items[0].SKU != "A-1" || r1.Items[0].Email == nil || r1.Items[1].Email != nil ||
		len(r1.Attrs) != 1 || r1.Attrs[0].Key != "owner" || !strings.Contains(r1.Attrs[0].Value, "@") ||
		!strings.Contains(r1.Contact.Email, "@") || len(r1.Plain) != 2 || r1.Plain[1] != "4" {
		t.Errorf("first record: %s", lines[0])
	}
	if r2.ID != "2" || len(r2.Tags) != 0 || len(r2.Items) != 0 || len(r2.Attrs) != 0 || len(r2.Plain) != 0 {
		t.Errorf("second record: %s", lines[1])
	}
	// The same email gets the same replacement wherever it sits.
	if r1.Tags[1] != r1.Contact.Email || r1.Attrs[0].Value != r1.Contact.Email || *r1.Items[0].Email != r1.Contact.Email {
		t.Errorf("one email, several replacements")
	}
}

func TestNestedParquetToTables(t *testing.T) {
	for _, kind := range []string{"csv", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			d := t.TempDir()
			src, out := filepath.Join(d, "n.parquet"), filepath.Join(d, "n."+map[string]string{"csv": "csv", "sqlite": "db"}[kind])
			nParquet(t, src)
			xRun(t, &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
				Output: config.Endpoint{Type: kind, Path: out}, Tables: []config.Table{{Name: "n", Columns: nCols()}}})
			xNoCanary(t, out, xEmail, "second.canary")
			if kind != "csv" {
				return
			}
			f, _ := os.Open(out)
			defer f.Close()
			recs, err := csv.NewReader(f).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(recs[0], ",") != "id,tags,items,attrs,contact.email,plain" {
				t.Errorf("header: %v", recs[0])
			}
			if !strings.HasPrefix(recs[1][2], `[{"sku":"A-1","email":"`) || recs[1][5] != "[3,4]" || recs[2][1] != "[]" {
				t.Errorf("rows: %q", recs[1:])
			}
		})
	}
}

func TestNestedAndInt96NotRewrittenAsParquet(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "n.parquet")
	nParquet(t, src)
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: src},
		Output: config.Endpoint{Type: "parquet", Path: filepath.Join(d, "o.parquet")}, Tables: []config.Table{{Name: "n", Columns: nCols()}}}
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")}); !errors.Is(err, store.ErrParquetNotRewritable) {
		t.Errorf("nested to Parquet: %v", err)
	}

	type R struct {
		At deprecated.Int96 `parquet:"at"`
	}
	// 2020-05-06 07:08:09.123456789 as Julian day and nanoseconds of the day.
	at := time.Date(2020, 5, 6, 7, 8, 9, 123456789, time.UTC)
	nanos := uint64(at.Sub(time.Date(2020, 5, 6, 0, 0, 0, 0, time.UTC)))
	day := uint32(at.Unix()/86400 + 2440588)
	i96 := filepath.Join(d, "i96.parquet")
	if err := pq.WriteFile(i96, []R{{deprecated.Int96{uint32(nanos), uint32(nanos >> 32), day}}}); err != nil {
		t.Fatal(err)
	}
	cfg = &config.Config{Version: config.Version, Source: config.Endpoint{Type: "parquet", Path: i96},
		Output: config.Endpoint{Type: "csv", Path: filepath.Join(d, "i96.csv")}, Tables: []config.Table{{Name: "i96", Columns: cols("at", "keep")}}}
	xRun(t, cfg)
	b, _ := os.ReadFile(filepath.Join(d, "i96.csv"))
	if got := strings.TrimSpace(string(b)); got != "at\n2020-05-06T07:08:09.123456789" {
		t.Errorf("INT96 as CSV: %q", got)
	}
	cfg.Output = config.Endpoint{Type: "parquet", Path: filepath.Join(d, "i96.out.parquet")}
	if _, err := Run(context.Background(), cfg, Options{Key: []byte("cross-format-test-key")}); !errors.Is(err, store.ErrParquetNotRewritable) {
		t.Errorf("INT96 to Parquet: %v", err)
	}
}
