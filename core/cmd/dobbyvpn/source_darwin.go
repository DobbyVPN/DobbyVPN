package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func resolveSourcePath(path string) (string, error) { return filepath.EvalSymlinks(path) }

func openResolvedSource(path string) (*os.File, error) {
	// The path is already resolved. Refuse replacement links in any component
	// without opening its parent for directory listing.
	file, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW_ANY, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(file), path), nil
}
