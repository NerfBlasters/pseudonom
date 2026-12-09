package pipeline

// Privacy regression tests for Parquet: known canary values must not survive
// anywhere in a sanitized file, a report, an error, or a leftover temp file.
// The output is checked structure by structure (footer, key/value metadata,
// statistics, column and offset indexes, every page body after
// decompression, dictionary pages included) with code that does not share
// the reader the implementation uses, plus a raw byte scan as a backstop.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
	pq "github.com/parquet-go/parquet-go"
	pqsnappy "github.com/parquet-go/parquet-go/compress/snappy"
	pqzstd "github.com/parquet-go/parquet-go/compress/zstd"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"

	"github.com/NerfBlasters/pseudonom/internal/config"
)

// Every canary is a value a pattern must replace entirely.
var privCanaries = []string{
	"canary.quixtrander@corp-canary-domain.test",
	"Zebulonia", "Quixtrander",
	"078-05-1120",
	"415-555-0199",
	"4111-1111-1111-1111",
	"198.51.100.77",
}

type privContact struct {
	Email *string `parquet:"email,optional,dict"`
	Phone *string `parquet:"phone,optional"`
}

type privAddress struct {
	Street string `parquet:"street"`
}

type privProfile struct {
	Address privAddress `parquet:"address"`
	SSN     string      `parquet:"ssn"`
}

type privRow struct {
	Given   string      `parquet:"given,dict"`
	Family  string      `parquet:"family"`
	Contact privContact `parquet:"contact"`
	Profile privProfile `parquet:"profile"`
	Note    string      `parquet:"note"`
	Card    string      `parquet:"card"`
	IP      string      `parquet:"ip"`
	Account int64       `parquet:"account"`
	Branch  int32       `parquet:"branch"`
	Visits  int64       `parquet:"visits"`
	Score   float64     `parquet:"score"`
}

func privRows(n int) []privRow {
	email, phone := privCanaries[0], privCanaries[4]
	rows := make([]privRow, n)
	for i := range rows {
		r := &rows[i]
		r.Given, r.Family = privCanaries[1], privCanaries[2]
		if i%3 != 1 { // some nulls in a nested optional column
			r.Contact.Email = &email
		}
		if i%4 != 2 {
			r.Contact.Phone = &phone
		}
		r.Profile.Address.Street = fmt.Sprintf("%d Canaryvale Road", 100+i)
		r.Profile.SSN = privCanaries[3]
		r.Note = fmt.Sprintf("Call %s or mail %s; SSN %s, card %s, from %s", phone, email, privCanaries[3], privCanaries[5], privCanaries[6])
		r.Card = privCanaries[5]
		r.IP = privCanaries[6]
		r.Account = int64(100 + i*37%9900) // 3- and 4-digit ids
		r.Branch = int32(7 + i%5)
		r.Visits = int64(i)
		r.Score = float64(i) / 3
	}
	return rows
}

var privColumns = []config.Column{
	{Name: "given", Pattern: "given_name"},
	{Name: "family", Pattern: "family_name"},
	{Name: "contact.email", Pattern: "email"},
	{Name: "contact.phone", Pattern: "phone"},
	{Name: "profile.address.street", Pattern: "street_address"},
	{Name: "profile.ssn", Pattern: "ssn"},
	{Name: "note", Pattern: "free_text"},
	{Name: "card", Pattern: "credit_card"},
	{Name: "ip", Pattern: "ip_address"},
	{Name: "account", Pattern: "scramble"},
	{Name: "branch", Pattern: "keep"},
	{Name: "visits", Pattern: "keep"},
	{Name: "score", Pattern: "keep"},
}

// privWriteSource writes rows with everything a hostile or careless producer
// might leave in a file: canaries in key/value metadata (including the keys
// Arrow and pandas use), statistics and page indexes (on by default), a bloom
// filter, dictionary pages, and several row groups.
func privWriteSource(t *testing.T, path string, rows []privRow, opts ...pq.WriterOption) {
	t.Helper()
	all := append([]pq.WriterOption{
		pq.MaxRowsPerRowGroup(7),
		pq.KeyValueMetadata("ARROW:schema", "c2NoZW1h"+privCanaries[0]),
		pq.KeyValueMetadata("pandas", `{"index_columns":["`+privCanaries[1]+`"]}`),
		pq.KeyValueMetadata("owner", privCanaries[2]),
		pq.BloomFilters(pq.SplitBlockFilter(10, "contact", "email")),
	}, opts...)
	if err := pq.WriteFile(path, rows, all...); err != nil {
		t.Fatal(err)
	}
}

func privConfig(src, out string) *config.Config {
	return &config.Config{Version: config.Version,
		Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "people", Columns: append([]config.Column(nil), privColumns...)}}}
}

func privRun(cfg *config.Config) (*Report, error) {
	return Run(context.Background(), cfg, Options{Key: []byte("privacy-test-key-0123456789")})
}

// --- independent structural scan of an output file ----------------------------

type privHit struct{ where, canary string }

func privFind(where string, b []byte, out *[]privHit) {
	for _, c := range privCanaries {
		if bytes.Contains(b, []byte(c)) {
			*out = append(*out, privHit{where, c})
		}
	}
}

func privDecompress(codec format.CompressionCodec, b []byte, size int32) ([]byte, error) {
	switch codec {
	case format.Uncompressed:
		return b, nil
	case format.Snappy:
		return snappy.Decode(nil, b)
	case format.Zstd:
		d, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return nil, err
		}
		defer d.Close()
		return d.DecodeAll(b, nil)
	}
	return nil, fmt.Errorf("codec %v not handled by the scanner", codec)
}

// privScan returns every place a canary appears in the file's structures.
func privScan(t *testing.T, path string) []privHit {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var hits []privHit
	privFind("raw bytes", raw, &hits)
	n := len(raw)
	if n < 12 || string(raw[:4]) != "PAR1" || string(raw[n-4:]) != "PAR1" {
		t.Fatal("output is not a Parquet file")
	}
	flen := int(binary.LittleEndian.Uint32(raw[n-8:]))
	footer := raw[n-8-flen : n-8]
	privFind("footer", footer, &hits)
	var m format.FileMetaData
	if err := thrift.Unmarshal(&thrift.CompactProtocol{}, footer, &m); err != nil {
		t.Fatal(err)
	}
	for _, kv := range m.KeyValueMetadata {
		privFind("key/value metadata "+kv.Key, []byte(kv.Key+kv.Value), &hits)
	}
	for gi, g := range m.RowGroups {
		for _, c := range g.Columns {
			md := c.MetaData
			where := fmt.Sprintf("group %d column %s", gi, strings.Join(md.PathInSchema, "."))
			s := md.Statistics
			for _, b := range [][]byte{s.Min, s.Max, s.MinValue, s.MaxValue} {
				privFind(where+" statistics", b, &hits)
			}
			for _, kv := range md.KeyValueMetadata {
				privFind(where+" metadata", []byte(kv.Key+kv.Value), &hits)
			}
			if c.ColumnIndexLength > 0 {
				var ci format.ColumnIndex
				b := raw[c.ColumnIndexOffset : c.ColumnIndexOffset+int64(c.ColumnIndexLength)]
				if err := thrift.Unmarshal(&thrift.CompactProtocol{}, b, &ci); err != nil {
					t.Fatalf("%s: column index: %v", where, err)
				}
				for _, v := range append(append([][]byte(nil), ci.MinValues...), ci.MaxValues...) {
					privFind(where+" column index", v, &hits)
				}
			}
			if md.BloomFilterOffset > 0 {
				hits = append(hits, privHit{where + " bloom filter", "(present)"})
			}
			// Walk the pages and look inside each decompressed body.
			off := md.DataPageOffset
			if md.DictionaryPageOffset > 0 && md.DictionaryPageOffset < off {
				off = md.DictionaryPageOffset
			}
			end := off + md.TotalCompressedSize
			for off < end {
				r := (&thrift.CompactProtocol{}).NewReaderFromBytes(raw[off:end])
				var h format.PageHeader
				if err := thrift.NewDecoder(r).Decode(&h); err != nil {
					t.Fatalf("%s: page header: %v", where, err)
				}
				body := raw[off+int64(r.BytesRead()) : off+int64(r.BytesRead())+int64(h.CompressedPageSize)]
				kind := "data page"
				if h.Type == format.DictionaryPage {
					kind = "dictionary page"
				}
				if h.Type == format.DataPageV2 {
					// Levels are stored uncompressed in front of the values.
					lv := int(h.DataPageHeaderV2.V.DefinitionLevelsByteLength + h.DataPageHeaderV2.V.RepetitionLevelsByteLength)
					if h.DataPageHeaderV2.V.IsCompressed.Valid && !h.DataPageHeaderV2.V.IsCompressed.V {
						privFind(where+" "+kind, body, &hits)
					} else {
						plain, err := privDecompress(md.Codec, body[lv:], h.UncompressedPageSize)
						if err != nil {
							t.Fatalf("%s: %s: %v", where, kind, err)
						}
						privFind(where+" "+kind, plain, &hits)
					}
				} else {
					plain, err := privDecompress(md.Codec, body, h.UncompressedPageSize)
					if err != nil {
						t.Fatalf("%s: %s: %v", where, kind, err)
					}
					privFind(where+" "+kind, plain, &hits)
				}
				off += int64(r.BytesRead()) + int64(h.CompressedPageSize)
			}
		}
	}
	return hits
}

// privLeftovers lists files in dir other than the ones named.
func privLeftovers(t *testing.T, dir string, expected ...string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, e := range expected {
		want[e] = true
	}
	var extra []string
	for _, e := range ents {
		if !want[e.Name()] {
			extra = append(extra, e.Name())
		}
	}
	return extra
}

// --- tests --------------------------------------------------------------------

func TestParquetPrivacyNoCanarySurvives(t *testing.T) {
	for _, c := range []struct {
		name string
		opt  pq.WriterOption
	}{{"snappy", pq.Compression(&pqsnappy.Codec{})}, {"zstd", pq.Compression(&pqzstd.Codec{})}, {"uncompressed", pq.Compression(&pq.Uncompressed)}} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "people.parquet"), filepath.Join(dir, "people.sanitized.parquet")
			privWriteSource(t, src, privRows(40), c.opt)
			// The source really does carry canaries in each structure the
			// scan checks; otherwise a clean output proves nothing.
			srcHits := map[string]bool{}
			for _, h := range privScan(t, src) {
				w := h.where
				for _, k := range []string{"key/value", "statistics", "column index", "dictionary page", "bloom"} {
					if strings.Contains(w, k) {
						srcHits[k] = true
					}
				}
			}
			for _, k := range []string{"key/value", "statistics", "column index", "dictionary page", "bloom"} {
				if !srcHits[k] {
					t.Fatalf("fixture problem: the source has no canary in %s", k)
				}
			}

			rep, err := privRun(privConfig(src, out))
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range privScan(t, out) {
				t.Errorf("canary %q survived in %s", h.canary, h.where)
			}
			repJSON, _ := json.Marshal(rep)
			privFind("report", repJSON, new([]privHit))
			for _, c := range privCanaries {
				if bytes.Contains(repJSON, []byte(c)) {
					t.Errorf("canary %q in the run report", c)
				}
			}
			if extra := privLeftovers(t, dir, "people.parquet", "people.sanitized.parquet"); len(extra) > 0 {
				t.Errorf("files left behind: %v", extra)
			}

			// An independent reader (the library's generic row reader, not
			// the source code under test) sees the same rows, in order, with
			// kept columns unchanged and nulls still null.
			got, err := pq.ReadFile[privRow](out)
			if err != nil {
				t.Fatal(err)
			}
			want := privRows(40)
			if len(got) != len(want) {
				t.Fatalf("rows: got %d, want %d", len(got), len(want))
			}
			for i := range got {
				g, w := got[i], want[i]
				if (g.Contact.Email == nil) != (w.Contact.Email == nil) || (g.Contact.Phone == nil) != (w.Contact.Phone == nil) {
					t.Fatalf("row %d: null pattern changed", i)
				}
				if g.Branch != w.Branch || g.Visits != w.Visits || g.Score != w.Score {
					t.Fatalf("row %d: a kept column changed", i)
				}
				if g.Given == w.Given || g.Family == w.Family || g.Profile.SSN == w.Profile.SSN || g.Card == w.Card || g.IP == w.IP {
					t.Fatalf("row %d: a pseudonymized column is unchanged", i)
				}
			}
		})
	}
}

func TestParquetPrivacySchemaPreserved(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "people.parquet"), filepath.Join(dir, "out.parquet")
	privWriteSource(t, src, privRows(20))
	if _, err := privRun(privConfig(src, out)); err != nil {
		t.Fatal(err)
	}
	open := func(p string) *pq.File {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		st, _ := f.Stat()
		pf, err := pq.OpenFile(f, st.Size())
		if err != nil {
			t.Fatal(err)
		}
		return pf
	}
	a, b := open(src).Schema(), open(out).Schema()
	if a.String() != b.String() {
		t.Errorf("schema changed:\nsource: %s\noutput: %s", a, b)
	}
}

func TestParquetPrivacyDeterministic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "people.parquet")
	rows := privRows(40) // 6 row groups of 7 rows; the same identity in every one
	privWriteSource(t, src, rows)
	var outs [2][]privRow
	for i := range outs {
		out := filepath.Join(dir, fmt.Sprintf("out%d.parquet", i))
		if _, err := privRun(privConfig(src, out)); err != nil {
			t.Fatal(err)
		}
		got, err := pq.ReadFile[privRow](out)
		if err != nil {
			t.Fatal(err)
		}
		outs[i] = got
	}
	first := outs[0][0]
	var email string
	for i, g := range outs[0] {
		if g.Given != first.Given || g.Family != first.Family || g.Profile.SSN != first.Profile.SSN {
			t.Fatalf("row %d (row group %d): the same person got a different pseudonym", i, i/7)
		}
		if g.Contact.Email != nil {
			if email == "" {
				email = *g.Contact.Email
			} else if *g.Contact.Email != email {
				t.Fatalf("row %d: the same email got a different pseudonym", i)
			}
		}
	}
	for i := range outs[0] {
		a, _ := json.Marshal(outs[0][i])
		b, _ := json.Marshal(outs[1][i])
		if !bytes.Equal(a, b) {
			t.Fatalf("row %d differs between two runs with the same key", i)
		}
	}

	// The same identities through the CSV path, with the same key, get the
	// same pseudonyms: Parquet must not have its own mapping.
	csvPath, csvOut := filepath.Join(dir, "people.csv"), filepath.Join(dir, "people.sanitized.csv")
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write([]string{"given", "family", "email", "ssn"})
	w.Write([]string{rows[0].Given, rows[0].Family, *rows[0].Contact.Email, rows[0].Profile.SSN})
	w.Flush()
	os.WriteFile(csvPath, buf.Bytes(), 0o600)
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: config.CSV, Path: csvPath}, Output: config.Endpoint{Type: config.CSV, Path: csvOut},
		Tables: []config.Table{{Name: "people", Columns: []config.Column{{Name: "given", Pattern: "given_name"}, {Name: "family", Pattern: "family_name"}, {Name: "email", Pattern: "email"}, {Name: "ssn", Pattern: "ssn"}}}}}
	if _, err := privRun(cfg); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(csvOut)
	recs, _ := csv.NewReader(bytes.NewReader(b)).ReadAll()
	if len(recs) != 2 || recs[1][0] != first.Given || recs[1][1] != first.Family || recs[1][2] != email || recs[1][3] != first.Profile.SSN {
		t.Errorf("CSV and Parquet runs with one key disagree: csv=%v parquet=%v %v %v %v", recs[1:], first.Given, first.Family, email, first.Profile.SSN)
	}
}

// Numeric identifiers must stay one-to-one: two customers must not end up
// sharing an account number, or joins on it break.
func TestParquetPrivacyNumericIDsInjective(t *testing.T) {
	type idRow struct {
		Account int64 `parquet:"account"`
		Small   int32 `parquet:"small"`
	}
	var rows []idRow
	for i := int64(1); i <= 20000; i++ {
		rows = append(rows, idRow{Account: i, Small: int32(i)})
	}
	dir := t.TempDir()
	src, out := filepath.Join(dir, "ids.parquet"), filepath.Join(dir, "out.parquet")
	if err := pq.WriteFile(src, rows); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "ids", Columns: []config.Column{{Name: "account", Pattern: "scramble"}, {Name: "small", Pattern: "scramble"}}}}}
	if _, err := privRun(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := pq.ReadFile[idRow](out)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]int64{}
	collisions := 0
	for i, g := range got {
		if prev, dup := seen[g.Account]; dup {
			if collisions < 3 {
				t.Errorf("accounts %d and %d both became %d", prev, rows[i].Account, g.Account)
			}
			collisions++
		}
		seen[g.Account] = rows[i].Account
	}
	if collisions > 0 {
		t.Errorf("%d of %d distinct account numbers collided", collisions, len(rows))
	}
}

// Values at the edge of the type's range must either come out as a valid
// value of the same type or fail the run cleanly, with nothing written.
func TestParquetPrivacyNumericRange(t *testing.T) {
	type wide struct {
		V int64 `parquet:"v"`
	}
	dir := t.TempDir()
	src, out := filepath.Join(dir, "w.parquet"), filepath.Join(dir, "out.parquet")
	var rows []wide
	for i := int64(0); i < 200; i++ {
		rows = append(rows, wide{V: 9_000_000_000_000_000_000 + i*1_000_000_000_000_000})
	}
	if err := pq.WriteFile(src, rows); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version, Source: config.Endpoint{Type: config.Parquet, Path: src}, Output: config.Endpoint{Type: config.Parquet, Path: out},
		Tables: []config.Table{{Name: "w", Columns: []config.Column{{Name: "v", Pattern: "scramble"}}}}}
	_, err := privRun(cfg)
	if err != nil {
		if _, statErr := os.Stat(out); statErr == nil {
			t.Error("a failed run left an output file")
		}
		if extra := privLeftovers(t, dir, "w.parquet"); len(extra) > 0 {
			t.Errorf("files left behind: %v", extra)
		}
		t.Logf("19-digit ids with scramble: run failed cleanly: %v", err)
		return
	}
	got, err := pq.ReadFile[wide](out)
	if err != nil || len(got) != len(rows) {
		t.Fatalf("output unreadable or short: %v", err)
	}
}

func TestParquetPrivacyFailuresLeaveNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir, src, out string) *config.Config
	}{
		{"pattern-incompatible-with-type", func(t *testing.T, dir, src, out string) *config.Config {
			cfg := privConfig(src, out)
			cfg.Tables[0].Columns[10].Pattern = "token" // branch is INT32; a hex digest cannot fit
			return cfg
		}},
		{"corrupt-last-row-group", func(t *testing.T, dir, src, out string) *config.Config {
			// Earlier row groups are fine, so some rows reach the writer
			// before the failure.
			b, _ := os.ReadFile(src)
			n := len(b)
			flen := int(binary.LittleEndian.Uint32(b[n-8:]))
			var m format.FileMetaData
			if err := thrift.Unmarshal(&thrift.CompactProtocol{}, b[n-8-flen:n-8], &m); err != nil {
				t.Fatal(err)
			}
			last := m.RowGroups[len(m.RowGroups)-1].Columns[6].MetaData // note
			for i := int64(0); i < last.TotalCompressedSize; i++ {
				b[last.DataPageOffset+i] ^= 0x5a
			}
			os.WriteFile(src, b, 0o600)
			return privConfig(src, out)
		}},
		{"output-dir-read-only", func(t *testing.T, dir, src, out string) *config.Config {
			ro := filepath.Join(dir, "ro")
			os.Mkdir(ro, 0o500)
			t.Cleanup(func() { os.Chmod(ro, 0o700) })
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			return privConfig(src, filepath.Join(ro, "out.parquet"))
		}},
		{"output-is-directory", func(t *testing.T, dir, src, out string) *config.Config {
			os.Mkdir(out, 0o700)
			cfg := privConfig(src, out)
			cfg.Output.IfExists = "replace"
			return cfg
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "people.parquet"), filepath.Join(dir, "people.sanitized.parquet")
			privWriteSource(t, src, privRows(40), pq.Compression(&pqsnappy.Codec{}))
			cfg := c.setup(t, dir, src, out)
			before := privLeftovers(t, dir)
			_, err := privRun(cfg)
			if err == nil {
				t.Fatal("the run succeeded")
			}
			for _, canary := range privCanaries {
				if strings.Contains(err.Error(), canary) {
					t.Errorf("the error contains canary %q", canary)
				}
			}
			after := privLeftovers(t, dir)
			if len(after) != len(before) {
				t.Errorf("files before %v, after %v", before, after)
			}
			if st, err := os.Stat(cfg.Output.Path); err == nil && !st.IsDir() {
				t.Error("an output file exists after a failed run")
			}
		})
	}
}

func TestParquetPrivacyOutputSymlink(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "people.parquet"), filepath.Join(dir, "out.parquet")
	privWriteSource(t, src, privRows(10))
	victim := filepath.Join(dir, "victim.txt")
	os.WriteFile(victim, []byte("do not touch"), 0o600)
	if err := os.Symlink(victim, out); err != nil {
		t.Skip("symlinks unavailable")
	}
	cfg := privConfig(src, out)
	cfg.Output.IfExists = "replace"
	_, err := privRun(cfg)
	if b, _ := os.ReadFile(victim); string(b) != "do not touch" {
		t.Fatal("the run wrote through a symlink at the output path")
	}
	if err == nil {
		// Replacing the link itself is acceptable; following it is not.
		if st, _ := os.Lstat(out); st.Mode()&os.ModeSymlink != 0 {
			t.Error("the run reported success but the output is still the symlink")
		}
	}
	// A symlink to the input with replace must never be followed.
	os.Remove(out)
	os.Symlink(src, out)
	before, _ := os.ReadFile(src)
	_, _ = privRun(cfg)
	if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
		t.Fatal("the input file was modified through an output symlink")
	}
}
