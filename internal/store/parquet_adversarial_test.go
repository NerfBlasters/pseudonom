package store

// Hostile and malformed Parquet inputs. Every fixture is built in memory by
// the test, is a few KiB on disk, and expands to at most advBombMiB when a
// decoder is fooled, so the suite is safe to run anywhere. Each case must:
// return an error (not panic, not hang), stay inside a heap budget, and keep
// the data canary out of the error text.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
	pq "github.com/parquet-go/parquet-go"
	pqsnappy "github.com/parquet-go/parquet-go/compress/snappy"
	pqzstd "github.com/parquet-go/parquet-go/compress/zstd"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

const (
	advCanary    = "CANARY-ADV-7f3a9c"
	advBombMiB   = 64       // what a fooled decoder would produce
	advHeapLimit = 48 << 20 // bytes a rejected file may cause to be allocated
)

// --- fixture construction ---------------------------------------------------

type advRow struct {
	ID    int64  `parquet:"id"`
	Email string `parquet:"email,optional"`
	Note  string `parquet:"note"`
}

// advValid returns a small valid file whose values contain the canary.
func advValid(t testing.TB, opts ...pq.WriterOption) []byte {
	t.Helper()
	rows := make([]advRow, 40)
	for i := range rows {
		rows[i] = advRow{ID: int64(1000 + i), Email: fmt.Sprintf("%s-%d@example.test", advCanary, i), Note: advCanary}
	}
	var buf bytes.Buffer
	w := pq.NewGenericWriter[advRow](&buf, append([]pq.WriterOption{pq.MaxRowsPerRowGroup(16)}, opts...)...)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func advFooter(t testing.TB, b []byte) (*format.FileMetaData, int) {
	t.Helper()
	n := len(b)
	flen := int(binary.LittleEndian.Uint32(b[n-8:]))
	var m format.FileMetaData
	if err := thrift.Unmarshal(&thrift.CompactProtocol{}, b[n-8-flen:n-8], &m); err != nil {
		t.Fatal(err)
	}
	return &m, n - 8 - flen
}

// advRefooter replaces the footer of a valid file with a modified one.
func advRefooter(t testing.TB, b []byte, mutate func(*format.FileMetaData)) []byte {
	t.Helper()
	m, start := advFooter(t, b)
	mutate(m)
	return advAppendFooter(t, append([]byte(nil), b[:start]...), m)
}

func advAppendFooter(t testing.TB, body []byte, m *format.FileMetaData) []byte {
	t.Helper()
	footer, err := thrift.Marshal(&thrift.CompactProtocol{}, m)
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, footer...)
	body = binary.LittleEndian.AppendUint32(body, uint32(len(footer)))
	return append(body, "PAR1"...)
}

type advPage struct {
	header format.PageHeader
	body   []byte
}

func advDataPage(n int32, enc format.Encoding, body []byte, unc int32) advPage {
	h := format.PageHeader{Type: format.DataPage, UncompressedPageSize: unc, CompressedPageSize: int32(len(body))}
	h.DataPageHeader.V = format.DataPageHeader{NumValues: n, Encoding: enc, DefinitionLevelEncoding: format.RLE, RepetitionLevelEncoding: format.RLE}
	h.DataPageHeader.Valid = true
	return advPage{h, body}
}

// advHandmade builds a one-column, required, single-row-group file from raw
// pages, with a footer that agrees with the pages unless mutate changes it.
func advHandmade(t testing.TB, typ format.Type, codec format.CompressionCodec, numValues int64, pages []advPage, mutate func(*format.FileMetaData)) []byte {
	t.Helper()
	f := []byte("PAR1")
	first := int64(len(f))
	var dictOff int64
	var unc int64
	for i, p := range pages {
		if p.header.Type == format.DictionaryPage && i == 0 {
			dictOff = first
		}
		h, err := thrift.Marshal(&thrift.CompactProtocol{}, &p.header)
		if err != nil {
			t.Fatal(err)
		}
		unc += int64(len(h)) + int64(p.header.UncompressedPageSize)
		f = append(f, h...)
		f = append(f, p.body...)
	}
	dataOff := first
	if dictOff != 0 {
		h, _ := thrift.Marshal(&thrift.CompactProtocol{}, &pages[0].header)
		dataOff = first + int64(len(h)) + int64(len(pages[0].body))
	}
	m := &format.FileMetaData{Version: 1, NumRows: numValues}
	root := format.SchemaElement{Name: "schema"}
	root.NumChildren.V, root.NumChildren.Valid = 1, true
	leaf := format.SchemaElement{Name: "v"}
	leaf.Type.V, leaf.Type.Valid = typ, true
	leaf.RepetitionType.V, leaf.RepetitionType.Valid = format.Required, true
	m.Schema = []format.SchemaElement{root, leaf}
	cc := format.ColumnChunk{FileOffset: first}
	cc.MetaData = format.ColumnMetaData{Type: typ, Encoding: []format.Encoding{format.Plain}, PathInSchema: []string{"v"},
		Codec: codec, NumValues: numValues, TotalUncompressedSize: unc, TotalCompressedSize: int64(len(f)) - first,
		DataPageOffset: dataOff, DictionaryPageOffset: dictOff}
	m.RowGroups = []format.RowGroup{{Columns: []format.ColumnChunk{cc}, TotalByteSize: unc, NumRows: numValues}}
	if mutate != nil {
		mutate(m)
	}
	return advAppendFooter(t, f, m)
}

// advPlainString is one PLAIN BYTE_ARRAY value.
func advPlainString(s string) []byte {
	return append(binary.LittleEndian.AppendUint32(nil, uint32(len(s))), s...)
}

// advZstdBomb is a PLAIN BYTE_ARRAY value of advBombMiB MiB, zstd-compressed
// to a few KiB.
func advZstdBomb(t testing.TB) (compressed []byte, plainLen int) {
	t.Helper()
	n := advBombMiB << 20
	plain := make([]byte, 4+n)
	binary.LittleEndian.PutUint32(plain, uint32(n))
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		t.Fatal(err)
	}
	return enc.EncodeAll(plain, nil), len(plain)
}

// --- the harness ------------------------------------------------------------

// advOpenAndRead opens and fully reads a file the way a run does. It fails
// the test if that takes too long or allocates too much, and returns the
// error the source reported (nil if the file was accepted).
func advOpenAndRead(t *testing.T, name string, b []byte) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".parquet")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		err   error
		alloc uint64
		pnc   any
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			// A panic reaching here escaped the source's own recovery.
			if p := recover(); p != nil {
				r.pnc = p
			}
			done <- r
		}()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		src, err := OpenParquet(path)
		if err == nil {
			// Every way the pipeline reads a file: rows for Parquet output,
			// converted rows for other outputs, and records for nested files.
			if src.Nested() {
				err = src.Records(ctx, 0, func(any) error { return nil })
			} else {
				err = src.Read(ctx, "", func([]any) error { return nil })
				if p, perr := src.Portable(); perr == nil && err == nil {
					err = p.Read(ctx, "", func([]any) error { return nil })
				}
				if err == nil {
					err = src.Records(ctx, 0, func(any) error { return nil })
				}
			}
			src.Close()
		}
		runtime.ReadMemStats(&after)
		r.err, r.alloc = err, after.TotalAlloc-before.TotalAlloc
	}()
	select {
	case r := <-done:
		if r.pnc != nil {
			t.Fatalf("%s: panic escaped the Parquet source", name)
		}
		if r.alloc > advHeapLimit {
			t.Errorf("%s: allocated %d MiB (limit %d MiB)", name, r.alloc>>20, advHeapLimit>>20)
		}
		if r.err != nil && strings.Contains(r.err.Error(), advCanary) {
			t.Errorf("%s: the error message contains data from the file", name)
		}
		return r.err
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: did not finish within 30s", name)
	}
	return nil
}

func advMustReject(t *testing.T, name string, b []byte) {
	t.Helper()
	if err := advOpenAndRead(t, name, b); err == nil {
		t.Errorf("%s: accepted", name)
	}
}

// --- tests ------------------------------------------------------------------

func TestParquetAdversarialBaseline(t *testing.T) {
	// The mutations below must start from a file the source accepts,
	// otherwise every "rejected" result is meaningless.
	if err := advOpenAndRead(t, "valid", advValid(t)); err != nil {
		t.Fatalf("valid fixture rejected: %v", err)
	}
	if err := advOpenAndRead(t, "valid-handmade", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
		[]advPage{advDataPage(1, format.Plain, advPlainString(advCanary), int32(len(advPlainString(advCanary))))}, nil)); err != nil {
		t.Fatalf("valid hand-built fixture rejected: %v", err)
	}
}

func TestParquetAdversarialMagicAndTruncation(t *testing.T) {
	b := advValid(t)
	mut := func(f func(c []byte) []byte) []byte { return f(append([]byte(nil), b...)) }
	advMustReject(t, "empty", nil)
	advMustReject(t, "tiny", []byte("PAR1PAR1"))
	advMustReject(t, "bad-head-magic", mut(func(c []byte) []byte { copy(c, "PAR0"); return c }))
	advMustReject(t, "bad-tail-magic", mut(func(c []byte) []byte { copy(c[len(c)-4:], "PAR0"); return c }))
	advMustReject(t, "csv-renamed", []byte("id,email\n1,"+advCanary+"\n"))
	advMustReject(t, "encrypted-footer-magic", mut(func(c []byte) []byte { copy(c[len(c)-4:], "PARE"); return c }))
	advMustReject(t, "encrypted-head-magic", mut(func(c []byte) []byte { copy(c, "PARE"); return c }))
	for _, cut := range []int{1, 4, 7, 8, 9, 12, 100, len(b) / 2, len(b) - 13} {
		advMustReject(t, fmt.Sprintf("truncated-%d", cut), b[:len(b)-cut])
	}
	// Truncated, but with the tail magic restored so only lengths are wrong.
	for _, cut := range []int{16, 64, len(b) / 3} {
		c := append(append([]byte(nil), b[:len(b)-cut-8]...), b[len(b)-8:]...)
		advMustReject(t, fmt.Sprintf("truncated-retailed-%d", cut), c)
	}
}

func TestParquetAdversarialFooterLength(t *testing.T) {
	b := advValid(t)
	for _, n := range []uint32{0, 1, uint32(len(b) - 8), uint32(len(b)), uint32(len(b) * 4), math.MaxInt32, math.MaxUint32} {
		c := append([]byte(nil), b...)
		binary.LittleEndian.PutUint32(c[len(c)-8:], n)
		advMustReject(t, fmt.Sprintf("footer-length-%d", n), c)
	}
	// A footer of random bytes with a correct length.
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 50; i++ {
		junk := make([]byte, 1+r.Intn(512))
		r.Read(junk)
		c := append([]byte("PAR1"), junk...)
		c = binary.LittleEndian.AppendUint32(c, uint32(len(junk)))
		advMustReject(t, fmt.Sprintf("footer-junk-%d", i), append(c, "PAR1"...))
	}
}

func TestParquetAdversarialMetadata(t *testing.T) {
	b := advValid(t)
	cases := map[string]func(m *format.FileMetaData){
		"negative-num-rows":   func(m *format.FileMetaData) { m.NumRows = -1 },
		"num-rows-mismatch":   func(m *format.FileMetaData) { m.NumRows++ },
		"huge-num-rows":       func(m *format.FileMetaData) { m.NumRows = math.MaxInt64 },
		"group-rows-negative": func(m *format.FileMetaData) { m.RowGroups[0].NumRows = -5 },
		"group-rows-huge":     func(m *format.FileMetaData) { m.RowGroups[0].NumRows = math.MaxInt64 - 1 },
		"group-missing-column": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns = m.RowGroups[0].Columns[:1]
		},
		"column-num-values": func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.NumValues *= 1000 },
		"offset-negative":   func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.DataPageOffset = -100 },
		"offset-past-eof":   func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.DataPageOffset = 1 << 40 },
		"offset-overflow": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].MetaData.DataPageOffset = math.MaxInt64 - 2
			m.RowGroups[0].Columns[0].MetaData.TotalCompressedSize = 100
		},
		"offset-into-footer": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].MetaData.TotalCompressedSize += 1 << 20
		},
		"size-negative":           func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.TotalCompressedSize = -1 },
		"size-huge":               func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.TotalUncompressedSize = math.MaxInt64 },
		"dictionary-offset-wrong": func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.DictionaryPageOffset = 5 },
		"codec-lzo":               func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.Codec = format.LZO },
		"codec-lz4-hadoop":        func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.Codec = format.Lz4 },
		"codec-unknown":           func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.Codec = 77 },
		"codec-negative":          func(m *format.FileMetaData) { m.RowGroups[0].Columns[0].MetaData.Codec = -1 },
		"external-file-path": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].FilePath = "../../../../etc/passwd"
		},
		"encryption-algorithm": func(m *format.FileMetaData) {
			m.EncryptionAlgorithm.Value = &format.AesGcmV1{AadPrefix: []byte("x")}
		},
		"footer-signing-key": func(m *format.FileMetaData) { m.FooterSigningKeyMetadata = []byte("kms://attacker.example/key") },
		"column-crypto-metadata": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].CryptoMetadata.Value = &format.EncryptionWithFooterKey{}
		},
		"encrypted-column-metadata": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].EncryptedColumnMetadata = []byte{1, 2, 3}
		},
		"schema-no-leaves": func(m *format.FileMetaData) { m.Schema = m.Schema[:1] },
		"schema-children-too-many": func(m *format.FileMetaData) {
			m.Schema[0].NumChildren.V = 50
		},
		"schema-children-negative": func(m *format.FileMetaData) { m.Schema[0].NumChildren.V = -1 },
		"schema-leaf-with-children": func(m *format.FileMetaData) {
			m.Schema[1].NumChildren.V, m.Schema[1].NumChildren.Valid = 2, true
		},
		"schema-duplicate-name": func(m *format.FileMetaData) { m.Schema[2].Name = m.Schema[1].Name },
		"schema-name-newline":   func(m *format.FileMetaData) { m.Schema[1].Name = "id\nINFO forged log line" },
		"schema-name-invalid-utf8": func(m *format.FileMetaData) {
			m.Schema[1].Name = "\xff\xfe"
		},
		"schema-type-length-huge": func(m *format.FileMetaData) {
			m.Schema[1].Type.V = format.FixedLenByteArray
			m.Schema[1].TypeLength.V, m.Schema[1].TypeLength.Valid = math.MaxInt32, true
		},
		// parquet-go maps an unknown physical type to its NULL type and
		// reads every value as null: silent data loss, not an error.
		"schema-type-invalid": func(m *format.FileMetaData) { m.Schema[1].Type.V = 42 },
		"schema-chunk-type-mismatch": func(m *format.FileMetaData) {
			m.Schema[1].Type.V = format.ByteArray // the chunk holds INT64 values
		},
		"chunk-path-mismatch": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns[0].MetaData.PathInSchema = []string{"email"}
		},
		"group-num-columns-extra": func(m *format.FileMetaData) {
			m.RowGroups[0].Columns = append(m.RowGroups[0].Columns, m.RowGroups[0].Columns[0])
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) { advMustReject(t, name, advRefooter(t, b, mutate)) })
	}
}

func TestParquetAdversarialDeepSchema(t *testing.T) {
	for _, depth := range []int{20, 300, 5000} {
		m := &format.FileMetaData{Version: 1}
		for i := 0; i < depth; i++ {
			g := format.SchemaElement{Name: fmt.Sprintf("g%d", i)}
			g.NumChildren.V, g.NumChildren.Valid = 1, true
			if i > 0 {
				g.RepetitionType.V, g.RepetitionType.Valid = format.Optional, true
			}
			m.Schema = append(m.Schema, g)
		}
		leaf := format.SchemaElement{Name: "v"}
		leaf.Type.V, leaf.Type.Valid = format.Int64, true
		leaf.RepetitionType.V, leaf.RepetitionType.Valid = format.Optional, true
		m.Schema = append(m.Schema, leaf)
		advMustReject(t, fmt.Sprintf("depth-%d", depth), advAppendFooter(t, []byte("PAR1"), m))
	}
	// Very wide: more columns than any limit should allow, in a small footer.
	m := &format.FileMetaData{Version: 1}
	root := format.SchemaElement{Name: "schema"}
	root.NumChildren.V, root.NumChildren.Valid = 100000, true
	m.Schema = append(m.Schema, root)
	for i := 0; i < 100000; i++ {
		leaf := format.SchemaElement{Name: "c"}
		leaf.Type.V, leaf.Type.Valid = format.Boolean, true
		m.Schema = append(m.Schema, leaf)
	}
	advMustReject(t, "width-100000", advAppendFooter(t, []byte("PAR1"), m))
}

func TestParquetAdversarialPages(t *testing.T) {
	str := advPlainString(advCanary)
	plain := func(n int32) []advPage { return []advPage{advDataPage(n, format.Plain, str, int32(len(str)))} }

	t.Run("bomb-zstd-honest-header", func(t *testing.T) {
		z, n := advZstdBomb(t)
		advMustReject(t, "bomb-honest", advHandmade(t, format.ByteArray, format.Zstd, 1,
			[]advPage{advDataPage(1, format.Plain, z, int32(n))}, nil))
	})
	t.Run("bomb-zstd-lying-header", func(t *testing.T) {
		z, _ := advZstdBomb(t)
		advMustReject(t, "bomb-lying", advHandmade(t, format.ByteArray, format.Zstd, 1,
			[]advPage{advDataPage(1, format.Plain, z, int32(len(z)+16))}, nil))
	})
	t.Run("bomb-snappy-declared-length", func(t *testing.T) {
		// A snappy block's preamble declares its decoded length; claim 2 GiB.
		body := binary.AppendUvarint(nil, 2<<30)
		body = append(body, snappy.Encode(nil, str)[1:]...)
		advMustReject(t, "snappy-length", advHandmade(t, format.ByteArray, format.Snappy, 1,
			[]advPage{advDataPage(1, format.Plain, body, int32(len(str)))}, nil))
	})
	t.Run("page-uncompressed-size-max", func(t *testing.T) {
		p := plain(1)
		p[0].header.UncompressedPageSize = math.MaxInt32
		advMustReject(t, "unc-max", advHandmade(t, format.ByteArray, format.Snappy, 1, p, nil))
	})
	t.Run("page-sizes-negative", func(t *testing.T) {
		p := plain(1)
		p[0].header.UncompressedPageSize = -1
		advMustReject(t, "unc-neg", advHandmade(t, format.ByteArray, format.Uncompressed, 1, p, nil))
		p = plain(1)
		p[0].header.CompressedPageSize = -8
		advMustReject(t, "comp-neg", advHandmade(t, format.ByteArray, format.Uncompressed, 1, p, nil))
	})
	t.Run("page-compressed-size-past-chunk", func(t *testing.T) {
		p := plain(1)
		p[0].header.CompressedPageSize = 1 << 30
		advMustReject(t, "comp-big", advHandmade(t, format.ByteArray, format.Uncompressed, 1, p, nil))
	})
	t.Run("page-num-values-huge", func(t *testing.T) {
		advMustReject(t, "values-huge", advHandmade(t, format.ByteArray, format.Uncompressed, 1<<30, plain(1<<30), nil))
	})
	t.Run("string-length-prefix-huge", func(t *testing.T) {
		body := binary.LittleEndian.AppendUint32(nil, math.MaxInt32)
		body = append(body, advCanary...)
		advMustReject(t, "strlen", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{advDataPage(1, format.Plain, body, int32(len(body)))}, nil))
	})
	t.Run("string-length-prefix-past-page", func(t *testing.T) {
		body := binary.LittleEndian.AppendUint32(nil, uint32(len(advCanary)+40))
		body = append(body, advCanary...)
		advMustReject(t, "strlen-short", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{advDataPage(1, format.Plain, body, int32(len(body)))}, nil))
	})
	t.Run("dictionary-index-out-of-range", func(t *testing.T) {
		dict := format.PageHeader{Type: format.DictionaryPage, UncompressedPageSize: int32(len(str)), CompressedPageSize: int32(len(str))}
		dict.DictionaryPageHeader.V = format.DictionaryPageHeader{NumValues: 1, Encoding: format.Plain}
		dict.DictionaryPageHeader.Valid = true
		// bit width 3, one RLE run of length 1 holding index 5 (dictionary has 1 entry).
		idx := []byte{3, 1 << 1, 5}
		advMustReject(t, "dict-oob", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{{dict, str}, advDataPage(1, format.RLEDictionary, idx, int32(len(idx)))}, nil))
	})
	t.Run("dictionary-num-values-huge", func(t *testing.T) {
		dict := format.PageHeader{Type: format.DictionaryPage, UncompressedPageSize: int32(len(str)), CompressedPageSize: int32(len(str))}
		dict.DictionaryPageHeader.V = format.DictionaryPageHeader{NumValues: math.MaxInt32, Encoding: format.Plain}
		dict.DictionaryPageHeader.Valid = true
		idx := []byte{1, 1 << 1, 0}
		advMustReject(t, "dict-huge", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{{dict, str}, advDataPage(1, format.RLEDictionary, idx, int32(len(idx)))}, nil))
	})
	t.Run("rle-run-huge", func(t *testing.T) {
		// Dictionary indexes: one RLE run claiming 2^28 repetitions.
		dict := format.PageHeader{Type: format.DictionaryPage, UncompressedPageSize: int32(len(str)), CompressedPageSize: int32(len(str))}
		dict.DictionaryPageHeader.V = format.DictionaryPageHeader{NumValues: 1, Encoding: format.Plain}
		dict.DictionaryPageHeader.Valid = true
		idx := append([]byte{1}, binary.AppendUvarint(nil, (1<<28)<<1)...)
		idx = append(idx, 0)
		advMustReject(t, "rle-huge", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{{dict, str}, advDataPage(1, format.RLEDictionary, idx, int32(len(idx)))}, nil))
	})
	t.Run("unknown-encoding", func(t *testing.T) {
		advMustReject(t, "enc", advHandmade(t, format.ByteArray, format.Uncompressed, 1,
			[]advPage{advDataPage(1, 99, str, int32(len(str)))}, nil))
	})
	t.Run("unknown-page-type", func(t *testing.T) {
		p := plain(1)
		p[0].header.Type = 42
		advMustReject(t, "ptype", advHandmade(t, format.ByteArray, format.Uncompressed, 1, p, nil))
	})
	t.Run("int96", func(t *testing.T) {
		// INT96 is legacy but valid; whatever the source decides, it must
		// be a clean result, not a crash.
		body := make([]byte, 12)
		_ = advOpenAndRead(t, "int96", advHandmade(t, format.Int96, format.Uncompressed, 1,
			[]advPage{advDataPage(1, format.Plain, body, 12)}, nil))
	})
}

func TestParquetAdversarialCorruptCompressed(t *testing.T) {
	for _, codec := range []struct {
		name string
		opt  pq.WriterOption
	}{{"snappy", pq.Compression(&pqsnappy.Codec{})}, {"zstd", pq.Compression(&pqzstd.Codec{})}} {
		b := advValid(t, codec.opt)
		m, start := advFooter(t, b)
		r := rand.New(rand.NewSource(7))
		for i := 0; i < 40; i++ {
			c := append([]byte(nil), b...)
			// Flip bytes only inside column chunks so the footer stays valid
			// and the damage reaches the decompressor.
			col := m.RowGroups[r.Intn(len(m.RowGroups))].Columns[r.Intn(3)].MetaData
			lo := col.DataPageOffset
			if col.DictionaryPageOffset > 0 {
				lo = col.DictionaryPageOffset
			}
			hi := min(lo+col.TotalCompressedSize, int64(start))
			for k := 0; k < 1+r.Intn(4); k++ {
				c[lo+r.Int63n(hi-lo)] ^= byte(1 + r.Intn(255))
			}
			// Corruption may land in a value and decode fine: only absence of
			// crashes, hangs and blow-ups is required here.
			_ = advOpenAndRead(t, fmt.Sprintf("%s-corrupt-%d", codec.name, i), c)
		}
	}
}

// TestParquetAdversarialMutations flips random bytes anywhere in valid files
// (deterministic seed). It is a cheap stand-in for the fuzz target below.
func TestParquetAdversarialMutations(t *testing.T) {
	n := 600
	if testing.Short() {
		n = 100
	}
	seeds := [][]byte{advValid(t), advValid(t, pq.Compression(&pqsnappy.Codec{})), advValid(t, pq.Compression(&pqzstd.Codec{}))}
	r := rand.New(rand.NewSource(42))
	for i := 0; i < n; i++ {
		c := append([]byte(nil), seeds[i%len(seeds)]...)
		for k := 0; k < 1+r.Intn(8); k++ {
			c[r.Intn(len(c))] = byte(r.Intn(256))
		}
		_ = advOpenAndRead(t, fmt.Sprintf("mut-%d", i), c)
	}
}

func FuzzParquetOpenRead(f *testing.F) {
	f.Add(advValid(f))
	f.Add(advValid(f, pq.Compression(&pqsnappy.Codec{})))
	f.Add(advValid(f, pq.Compression(&pqzstd.Codec{})))
	f.Add(advNested(f))
	f.Fuzz(func(t *testing.T, b []byte) {
		_ = advOpenAndRead(t, "fuzz", b)
	})
}

func TestParquetAdversarialFileKinds(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.parquet")
	if err := os.WriteFile(real, advValid(t), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.parquet")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := OpenParquet(link); err == nil {
		t.Error("a symlinked source was opened")
	}
	if _, err := OpenParquet(dir); err == nil {
		t.Error("a directory was opened")
	}
	if _, err := OpenParquet(filepath.Join(dir, "missing.parquet")); err == nil {
		t.Error("a missing file was opened")
	}
}

// Errors must stay errors: a caller distinguishes a bad file from, say, a
// cancelled context.
func TestParquetAdversarialCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ok.parquet")
	if err := os.WriteFile(path, advValid(t), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := OpenParquet(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = src.Read(ctx, "", func([]any) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled read returned %v, want context.Canceled", err)
	}
}

// advNested is a small valid file with a list, a list of structs, a map, a
// bare repeated field and an INT96 column, as a fuzz seed.
func advNested(tb testing.TB) []byte {
	type item struct {
		K string  `parquet:"k"`
		V *string `parquet:"v,optional"`
	}
	type row struct {
		Tags  []string          `parquet:"tags,list"`
		Items []item            `parquet:"items,list"`
		Attrs map[string]string `parquet:"attrs"`
		Plain []int64           `parquet:"plain"`
		At    deprecated.Int96  `parquet:"at"`
	}
	v := "x"
	var buf bytes.Buffer
	rows := []row{{Tags: []string{"a", "b"}, Items: []item{{K: "k", V: &v}, {K: "j"}}, Attrs: map[string]string{"m": "n"}, Plain: []int64{1, 2}, At: deprecated.Int96{1, 0, 2459000}}, {}}
	if err := pq.Write(&buf, rows); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}
