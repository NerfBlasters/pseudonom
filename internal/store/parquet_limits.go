package store

import (
	"fmt"
	"os"
	"strconv"
)

const maxParquetPageBytes = 64 << 20

type parquetLimits struct{ rows, fileBytes, valueBytes, pageBytes int64 }

func readParquetLimits() (parquetLimits, error) {
	var l parquetLimits
	for _, setting := range []struct {
		name             string
		target           *int64
		initial, ceiling int64
	}{
		{"PSEUDONOM_PARQUET_MAX_ROWS", &l.rows, 10000000, 10000000},
		{"PSEUDONOM_PARQUET_MAX_FILE_BYTES", &l.fileBytes, 4 << 30, 4 << 30},
		{"PSEUDONOM_PARQUET_MAX_VALUE_BYTES", &l.valueBytes, 8 << 20, 8 << 20},
		{"PSEUDONOM_PARQUET_MAX_PAGE_BYTES", &l.pageBytes, 16 << 20, maxParquetPageBytes},
	} {
		*setting.target = setting.initial
		if raw := os.Getenv(setting.name); raw != "" {
			n, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || n < 1 || n > setting.ceiling {
				return l, fmt.Errorf("%s must be between 1 and %d", setting.name, setting.ceiling)
			}
			*setting.target = n
		}
	}
	return l, nil
}
