//go:build !unix

package store

import "os"

func openParquetHandle(path string) (*os.File, error) { return os.Open(path) }

// Portable Go has no directory-sync guarantee on these platforms.
func syncParquetDirectory(string) error { return nil }
