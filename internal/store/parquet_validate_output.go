package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"

	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/encoding/thrift"
)

var errOutputLayout = errors.New("Parquet output validation failed")

// Validate only a private file we just wrote. Its row group and page counts
// depend on our flush policy and can legitimately exceed the input caps.
// Compare the actual footer to the writer's metadata without allocating a
// second footer or passing a disk-supplied length to a deserializer.
func validateParquetOutput(ctx context.Context, f *os.File, w *pq.Writer, expected *pq.Schema, wantRows int64) error {
	st, e := f.Stat()
	if e != nil {
		return e
	}
	var head [4]byte
	var tail [8]byte
	if st.Size() < 12 {
		return errOutputLayout
	}
	if _, e = f.ReadAt(head[:], 0); e != nil {
		return e
	}
	if _, e = f.ReadAt(tail[:], st.Size()-8); e != nil {
		return e
	}
	length := int64(binary.LittleEndian.Uint32(tail[:4]))
	start := st.Size() - 8 - length
	if string(head[:]) != "PAR1" || string(tail[4:]) != "PAR1" || length <= 0 || start < 4 {
		return errOutputLayout
	}
	m := w.File().Metadata()
	if m.NumRows != wantRows || len(m.KeyValueMetadata) != 0 {
		return errOutputLayout
	}
	actual, wanted := sha256.New(), sha256.New()
	if _, e = io.Copy(actual, io.NewSectionReader(f, start, length)); e != nil {
		return e
	}
	protocol := thrift.CompactProtocol{}
	if e = thrift.NewEncoder(protocol.NewWriter(wanted)).Encode(m); e != nil || !bytes.Equal(actual.Sum(nil), wanted.Sum(nil)) {
		return errOutputLayout
	}
	leaves, e := parquetLeaves(m.Schema)
	if e != nil || len(leaves) != len(expected.Columns()) {
		return errOutputLayout
	}
	for i, path := range expected.Columns() {
		if !slices.Equal(path, leaves[i].path) {
			return errOutputLayout
		}
	}
	scratch := make([]byte, 1<<20)
	pages := math.MaxInt
	var rows int64
	for _, g := range m.RowGroups {
		if g.NumRows < 0 || g.NumRows > wantRows-rows || len(g.Columns) != len(leaves) {
			return errOutputLayout
		}
		rows += g.NumRows
		for i, c := range g.Columns {
			d := c.MetaData
			off := d.DataPageOffset
			if d.DictionaryPageOffset != 0 {
				off = d.DictionaryPageOffset
			}
			if off < 4 || off > start || d.TotalCompressedSize < 0 || d.TotalCompressedSize > start-off || d.NumValues != g.NumRows || d.Type != leaves[i].kind || !slices.Equal([]string(d.PathInSchema), leaves[i].path) {
				return errOutputLayout
			}
			if e := inspectPages(ctx, f, d, off, scratch, &pages, maxParquetPageBytes, false); e != nil {
				return e
			}
		}
	}
	if rows != wantRows {
		return errOutputLayout
	}
	return nil
}

func parquetRowsPerGroup(rows int64, columns int) int64 {
	// Reserve headroom below the input row-group and page limits for common
	// runs. Byte-based flushes still take priority for wide or long records.
	return max(2048, (rows+2047)/2048, (rows*int64(columns)+32767)/32768)
}
