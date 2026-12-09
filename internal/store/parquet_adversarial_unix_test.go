//go:build unix

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO or device named as the source must be refused without blocking:
// opening a FIFO for reading waits for a writer.
func TestParquetAdversarialSpecialFiles(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo.parquet")
	if err := syscall.Mkfifo(fifo, 0o600); err == nil {
		done := make(chan error, 1)
		go func() { _, err := OpenParquet(fifo); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Error("a FIFO was opened")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("opening a FIFO blocked")
		}
	}
	if _, err := os.Stat("/dev/zero"); err == nil {
		if _, err := OpenParquet("/dev/zero"); err == nil {
			t.Error("a device was opened")
		}
	}
}
