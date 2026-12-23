//go:build windows

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func desktopControlPipeOwner(handle windows.Handle) (string, bool, error) {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return "", false, err
	}
	if sd == nil {
		return "", false, errors.New("pipe security descriptor is unavailable")
	}
	owner, defaulted, err := sd.Owner()
	if err != nil {
		return "", false, err
	}
	if owner == nil {
		return "", true, nil
	}
	return owner.String(), defaulted, nil
}

func desktopControlPipePID(handle windows.Handle) (uint32, error) {
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(handle, &pid); err != nil {
		return 0, err
	}
	return pid, nil
}

func desktopControlCallerSID() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	if user == nil || user.User.Sid == nil {
		return "", errors.New("current user SID is unavailable")
	}
	return user.User.Sid.String(), nil
}

func desktopControlCreatorSID() (string, error) {
	return desktopControlCallerSID()
}

func canonicalWindowsFilePath(path string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(ptr, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return filepath.Clean(syscall.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, int(n)+1)
	}
}

func canonicalDesktopControlServerImage(path string, resolvePath func(string) (string, error)) (string, error) {
	if strings.HasPrefix(path, `\\`) {
		return "", errors.New("desktop control server process image is not a local path")
	}
	return resolvePath(path)
}

func desktopControlExpectedBackend(clientExecutable string) (string, error) {
	if strings.TrimSpace(clientExecutable) == "" {
		return "", errors.New("desktop control client image is unavailable")
	}
	client, err := canonicalWindowsFilePath(clientExecutable)
	if err != nil {
		return "", fmt.Errorf("resolve desktop control client image: %w", err)
	}
	backend := filepath.Join(filepath.Dir(client), "dobbyvpn-backend.exe")
	canonical, err := canonicalWindowsFilePath(backend)
	if err != nil {
		return "", fmt.Errorf("resolve desktop control backend image: %w", err)
	}
	return canonical, nil
}

func desktopControlProcessActive(process windows.Handle) error {
	var exitCode uint32
	if err := windows.GetExitCodeProcess(process, &exitCode); err != nil {
		return fmt.Errorf("query desktop control server process state: %w", err)
	}
	const stillActive = 259
	if exitCode != stillActive {
		return errors.New("desktop control server process has exited")
	}
	return nil
}

func openDesktopControlServerProcess(pid uint32, backend string) (*desktopControlServerProcess, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, fmt.Errorf("open desktop control server process: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = windows.CloseHandle(process)
		}
	}()
	if err := desktopControlProcessActive(process); err != nil {
		return nil, err
	}
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(process, 0, &buf[0], &size); err != nil {
		return nil, fmt.Errorf("query desktop control server process image: %w", err)
	}
	server, err := canonicalDesktopControlServerImage(syscall.UTF16ToString(buf[:size]), canonicalWindowsFilePath)
	if err != nil {
		return nil, fmt.Errorf("resolve desktop control server process image: %w", err)
	}
	if !strings.EqualFold(server, backend) {
		return nil, errors.New("desktop control server process is not the expected backend executable")
	}
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return nil, fmt.Errorf("query desktop control server token: %w", err)
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("query desktop control server user: %w", err)
	}
	if user == nil || user.User.Sid == nil {
		return nil, errors.New("desktop control server user SID is unavailable")
	}
	keep = true
	handle := process
	return &desktopControlServerProcess{
		sid: user.User.Sid.String(),
		checkAlive: func() error {
			return desktopControlProcessActive(handle)
		},
		release: func() { _ = windows.CloseHandle(handle) },
	}, nil
}

func verifyDesktopControlPipeServer(conn net.Conn) error {
	pipe, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("desktop control pipe handle is unavailable")
	}
	handle := windows.Handle(pipe.Fd())
	callerSID, err := desktopControlCallerSID()
	if err != nil {
		return fmt.Errorf("query desktop control caller: %w", err)
	}
	clientExecutable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("query desktop control client image: %w", err)
	}
	expectedBackend, err := desktopControlExpectedBackend(clientExecutable)
	if err != nil {
		return fmt.Errorf("verify desktop control backend image: %w", err)
	}
	probe := desktopControlServerProbe{
		callerSID: callerSID,
		pipeOwner: func() (string, bool, error) {
			return desktopControlPipeOwner(handle)
		},
		pipePID: func() (uint32, error) {
			return desktopControlPipePID(handle)
		},
		openServerProcess: func(pid uint32) (*desktopControlServerProcess, error) {
			return openDesktopControlServerProcess(pid, expectedBackend)
		},
	}
	return authenticateDesktopControlServer(probe)
}

func dialDesktopControlPipe(ctx context.Context, name string) (net.Conn, error) {
	return dialAuthenticatedDesktopControl(ctx, func(ctx context.Context) (net.Conn, error) {
		return winio.DialPipeAccess(ctx, name, desktopControlClientAccess)
	}, verifyDesktopControlPipeServer)
}
