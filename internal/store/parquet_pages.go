package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
	pq "github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

type checkedCodec struct {
	compress.Codec
	limit int64
}

var zstdReader = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxParquetPageBytes), zstd.WithDecodeAllCapLimit(true))
})

func (c checkedCodec) Decode(dst, src []byte) ([]byte, error) {
	if int64(len(dst)) > c.limit {
		return nil, errParquet
	}
	switch c.CompressionCodec() {
	case format.Gzip:
		reader, e := gzip.NewReader(bytes.NewReader(src))
		if e != nil {
			return nil, errParquet
		}
		defer reader.Close()
		out, e := io.ReadAll(io.LimitReader(reader, int64(len(dst))+1))
		if e != nil || len(out) > len(dst) {
			return nil, errParquet
		}
		copy(dst, out)
		return dst[:len(out)], nil
	case format.Snappy:
		n, e := snappy.DecodedLen(src)
		if e != nil || n > len(dst) {
			return nil, errParquet
		}
		return snappy.Decode(dst, src)
	case format.Zstd:
		dec, e := zstdReader()
		if e != nil {
			return nil, e
		}
		out, e := dec.DecodeAll(src, dst[:0:len(dst)])
		if e != nil || len(out) > len(dst) {
			return nil, errParquet
		}
		return out, nil
	}
	return nil, errParquet
}

func inspectPages(ctx context.Context, f *os.File, d format.ColumnMetaData, off int64, scratch []byte, budget *int, limit int64, repeated bool) error {
	switch d.Codec {
	case format.Uncompressed, format.Gzip, format.Snappy, format.Zstd:
	default:
		return errors.New("unsupported Parquet compression codec")
	}
	end := off + d.TotalCompressedSize
	var values, uncompressed int64
	sawData := false
	for off < end {
		if e := ctx.Err(); e != nil {
			return e
		}
		if *budget <= 0 {
			return errors.New("Parquet page count exceeds limit")
		}
		*budget--
		maxHeader := min(int64(len(scratch)), end-off)
		b := scratch[:min(maxHeader, 512)]
		if _, e := f.ReadAt(b, off); e != nil {
			return errParquet
		}
		if e := checkParquetThrift(b); e != nil {
			b = scratch[:maxHeader]
			if _, e = f.ReadAt(b, off); e != nil || checkParquetThrift(b) != nil {
				return errors.New("invalid Parquet page header or header exceeds 1 MiB")
			}
		}
		r := (&thrift.CompactProtocol{}).NewReaderFromBytes(b)
		var h format.PageHeader
		if e := thrift.NewDecoder(r).Decode(&h); e != nil {
			return errParquet
		}
		header := int64(r.BytesRead())
		next := off + header + int64(h.CompressedPageSize)
		if next > end || h.CompressedPageSize < 0 || h.UncompressedPageSize < 0 || int64(h.CompressedPageSize) > limit || int64(h.UncompressedPageSize) > limit {
			return errors.New("invalid or oversized Parquet page")
		}
		if d.Codec == format.Uncompressed && h.UncompressedPageSize != h.CompressedPageSize {
			return errParquet
		}
		uncompressed += header + int64(h.UncompressedPageSize)
		var n int32
		if h.Type != format.DictionaryPage && !sawData {
			if off != d.DataPageOffset {
				return errParquet
			}
			sawData = true
		}
		switch h.Type {
		case format.DictionaryPage:
			n = h.DictionaryPageHeader.V.NumValues
			if !h.DictionaryPageHeader.Valid || off != d.DictionaryPageOffset || n < 0 || n > 1<<20 {
				return errParquet
			}
		case format.DataPage:
			n = h.DataPageHeader.V.NumValues
			if !h.DataPageHeader.Valid {
				return errParquet
			}
			values += int64(n)
		case format.DataPageV2:
			p := h.DataPageHeaderV2.V
			n = p.NumValues
			levels := int64(p.DefinitionLevelsByteLength) + int64(p.RepetitionLevelsByteLength)
			// A page of a repeated column holds at least one value per row.
			if !h.DataPageHeaderV2.Valid || (!repeated && p.NumRows != n) || p.NumRows < 0 || p.NumRows > n || p.NumNulls < 0 || p.NumNulls > n || p.DefinitionLevelsByteLength < 0 || p.RepetitionLevelsByteLength < 0 || levels > int64(min(h.CompressedPageSize, h.UncompressedPageSize)) {
				return errParquet
			}
			values += int64(n)
		default:
			return errParquet
		}
		if n < 0 || n > 1<<20 || values > d.NumValues || uncompressed > d.TotalUncompressedSize {
			return errParquet
		}
		off = next
	}
	if values != d.NumValues || uncompressed != d.TotalUncompressedSize {
		return errParquet
	}
	return nil
}
func boundedParquetCodecs(limit int64) pq.FileOption {
	return pq.FileCompressionCodecs(checkedCodec{pq.LookupCompressionCodec(format.Gzip), limit}, checkedCodec{pq.LookupCompressionCodec(format.Snappy), limit}, checkedCodec{pq.LookupCompressionCodec(format.Zstd), limit})
}
