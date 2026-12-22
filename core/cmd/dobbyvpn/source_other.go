//go:build !linux && !darwin

package main

import (
	"os"
	"path/filepath"
)

func resolveSourcePath(path string) (string, error) { return filepath.EvalSymlinks(path) }

func openResolvedSource(path string) (*os.File, error) {
	return os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
}
