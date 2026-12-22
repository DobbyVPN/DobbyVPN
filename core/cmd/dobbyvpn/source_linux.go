package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// Linux descriptor links can point to kernel objects such as pipe:[123],
// which are not filesystem paths. Keep only a canonical caller-owned fd.
func descriptorSource(path string) (string, bool) {
	dir := filepath.Dir(path)
	if dir != "/dev/fd" && dir != "/proc/self/fd" {
		return "", false
	}
	name := filepath.Base(path)
	fd, err := strconv.ParseUint(name, 10, 31)
	if err != nil || strconv.FormatUint(fd, 10) != name {
		return "", false
	}
	return "/proc/self/fd/" + strconv.FormatUint(fd, 10), true
}

func resolveSourcePath(path string) (string, error) {
	if fd, ok := descriptorSource(path); ok {
		return fd, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	// EvalSymlinks followed a possible pipe into its synthetic target.
	// Follow terminal aliases only, bounded by Linux's 40-link limit.
	for range 40 {
		target, linkErr := os.Readlink(path)
		if linkErr != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		if fd, ok := descriptorSource(target); ok {
			return fd, nil
		}
		path = target
	}
	return resolved, err
}

func openResolvedSource(path string) (*os.File, error) {
	if fd, ok := descriptorSource(path); ok {
		// Reopen instead of adopting the descriptor owned by the caller.
		file, err := unix.Open(fd, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(file), fd), nil
	}
	// O_PATH needs search permission only. Bind the final lookup to this
	// directory and refuse a symlink substituted after EvalSymlinks.
	dir, err := unix.Open(filepath.Dir(path), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dir) }()
	file, err := unix.Openat(dir, filepath.Base(path), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(file), path), nil
}
