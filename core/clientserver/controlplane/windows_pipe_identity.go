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
	"unsafe"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const desktopControlServiceName = "DobbyVPN Go backend"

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

// desktopControlServicePID returns the running service's process ID. It
// returns errDesktopControlServiceNotInstalled only for an exact missing service.
func desktopControlServicePID() (uint32, error) {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, fmt.Errorf("open desktop control service manager: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(manager) }()
	name, err := windows.UTF16PtrFromString(desktopControlServiceName)
	if err != nil {
		return 0, err
	}
	service, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return 0, errDesktopControlServiceNotInstalled
		}
		return 0, fmt.Errorf("open desktop control service: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(service) }()
	var status windows.SERVICE_STATUS_PROCESS
	var needed uint32
	if err := windows.QueryServiceStatusEx(service, windows.SC_STATUS_PROCESS_INFO,
		(*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &needed); err != nil { // #nosec G103 -- fixed-size Win32 status structure.
		return 0, fmt.Errorf("query desktop control service status: %w", err)
	}
	if status.CurrentState != windows.SERVICE_RUNNING || status.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || status.ProcessId == 0 {
		return 0, errors.New("desktop control service is not running in its own process")
	}
	return status.ProcessId, nil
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

func openDesktopControlDirectProcess(pid uint32, backend string) (func(), error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, fmt.Errorf("open direct desktop control server process: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = windows.CloseHandle(process)
		}
	}()
	var exitCode uint32
	if err := windows.GetExitCodeProcess(process, &exitCode); err != nil {
		return nil, fmt.Errorf("query direct desktop control process state: %w", err)
	}
	if exitCode != 259 {
		return nil, errors.New("direct desktop control server process has exited")
	}
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(process, 0, &buf[0], &size); err != nil {
		return nil, fmt.Errorf("query direct desktop control process image: %w", err)
	}
	server, err := canonicalWindowsFilePath(syscall.UTF16ToString(buf[:size]))
	if err != nil {
		return nil, fmt.Errorf("resolve direct desktop control process image: %w", err)
	}
	if !strings.EqualFold(server, backend) {
		return nil, errors.New("direct desktop control process is not the expected backend executable")
	}
	keep = true
	return func() { _ = windows.CloseHandle(process) }, nil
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
		servicePID: desktopControlServicePID,
		openDirectProcess: func(pid uint32) (func(), error) {
			return openDesktopControlDirectProcess(pid, expectedBackend)
		},
	}
	return authenticateDesktopControlServer(probe)
}

func dialDesktopControlPipe(ctx context.Context, name string) (net.Conn, error) {
	return dialAuthenticatedDesktopControl(ctx, func(ctx context.Context) (net.Conn, error) {
		return winio.DialPipeAccess(ctx, name, desktopControlClientAccess)
	}, verifyDesktopControlPipeServer)
}
