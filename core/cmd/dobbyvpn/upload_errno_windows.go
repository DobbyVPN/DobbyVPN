package main

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// Winsock and Win32 report native codes. Keep the original in diagnostics.
func uploadPlatformCause(err error) error {
	var n syscall.Errno
	if errors.As(err, &n) {
		switch n {
		case windows.WSAECONNREFUSED:
			return syscall.ECONNREFUSED
		case windows.WSAECONNRESET:
			return syscall.ECONNRESET
		case windows.WSAEHOSTUNREACH, windows.WSAENETUNREACH:
			return syscall.ENETUNREACH
		case windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL:
			return syscall.ENOSPC
		case windows.ERROR_WRITE_PROTECT:
			return syscall.EROFS
		case windows.ERROR_IO_DEVICE:
			return syscall.EIO
		}
	}
	return err
}
