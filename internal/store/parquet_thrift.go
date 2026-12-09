package store

import "github.com/parquet-go/parquet-go/encoding/thrift"

// Bound container depth and work before the typed decoder allocates its Go
// objects. Parquet footer and page headers use structs and lists. Fail closed
// on other containers, including unknown extension fields using maps or sets.
func checkParquetThrift(data []byte) error {
	r := (&thrift.CompactProtocol{}).NewReaderFromBytes(data)
	budget := min(len(data), 1<<20)
	return checkThriftValue(r, thrift.STRUCT, 0, &budget, false)
}
func checkThriftValue(r thrift.BytesReader, t thrift.Type, depth int, budget *int, item bool) error {
	if depth > 32 || *budget <= 0 {
		return errParquet
	}
	*budget--
	var err error
	switch t {
	case thrift.STRUCT:
		for {
			f, e := r.ReadField()
			if e != nil {
				return errParquet
			}
			if f.Type == thrift.STOP {
				return nil
			}
			if e := checkThriftValue(r, f.Type, depth+1, budget, false); e != nil {
				return e
			}
		}
	case thrift.LIST:
		list, e := r.ReadList()
		if e != nil || list.Size < 0 || list.Size > 65536 || int(list.Size) > *budget {
			return errParquet
		}
		for i := int32(0); i < list.Size; i++ {
			if e := checkThriftValue(r, list.Type, depth+1, budget, true); e != nil {
				return e
			}
		}
	case thrift.TRUE, thrift.FALSE:
		if item {
			_, err = r.ReadBool()
		}
	case thrift.I8:
		_, err = r.ReadInt8()
	case thrift.I16:
		_, err = r.ReadInt16()
	case thrift.I32:
		_, err = r.ReadInt32()
	case thrift.I64:
		_, err = r.ReadInt64()
	case thrift.DOUBLE:
		_, err = r.ReadFloat64()
	case thrift.BINARY:
		_, err = r.ReadBytes()
	default:
		return errParquet
	}
	if err != nil {
		return errParquet
	}
	return nil
}
