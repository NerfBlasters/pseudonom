//go:build unix

package store

import (
	"golang.org/x/sys/unix"
	"os"
)

// O_NONBLOCK prevents a racing FIFO replacement from stalling open before
// fstat. O_NOFOLLOW rejects symlink replacements at the final component.
func openParquetHandle(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func syncParquetDirectory(dir string) error {
	f, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
