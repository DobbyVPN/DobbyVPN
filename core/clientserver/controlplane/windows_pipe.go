//go:build windows

package controlplane

import (
	"context"
	"fmt"
	"net"
	"unsafe"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const desktopControlPipeName = `\\.\pipe\DobbyVPN.Control`
const desktopControlServiceName = "DobbyVPN Go backend"

// DesktopControlPipeName returns the fixed native desktop endpoint.
func DesktopControlPipeName() string {
	return desktopControlPipeName
}

func DialDesktopControl(ctx context.Context) (net.Conn, error) {
	return dialDesktopControlPipe(ctx, DesktopControlPipeName())
}

func dialDesktopControlPipe(ctx context.Context, name string) (net.Conn, error) {
	return dialAuthenticatedDesktopControl(ctx, func(ctx context.Context) (net.Conn, error) {
		// go-winio connects with anonymous impersonation, including to a squatter.
		return winio.DialPipeAccess(ctx, name, desktopControlClientAccess)
	}, verifyDesktopControlPipeServer)
}

func verifyDesktopControlPipeServer(conn net.Conn) error {
	pipe, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return fmt.Errorf("desktop control pipe handle is unavailable")
	}
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("open desktop control service manager: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(manager) }()
	name, err := windows.UTF16PtrFromString(desktopControlServiceName)
	if err != nil {
		return err
	}
	service, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return fmt.Errorf("open desktop control service: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(service) }()
	return authenticateDesktopControlServer(desktopControlServerProbe{
		pipePID: func() (uint32, error) {
			var pid uint32
			err := windows.GetNamedPipeServerProcessId(windows.Handle(pipe.Fd()), &pid)
			return pid, err
		},
		servicePID: func() (uint32, error) {
			var status windows.SERVICE_STATUS_PROCESS
			var needed uint32
			if err := windows.QueryServiceStatusEx(service, windows.SC_STATUS_PROCESS_INFO,
				(*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &needed); err != nil { // #nosec G103 -- Win32 fills this fixed-size native status structure using the supplied size.
				return 0, err
			}
			if status.CurrentState != windows.SERVICE_RUNNING || status.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS {
				return 0, fmt.Errorf("desktop control service is not running in its own process")
			}
			return status.ProcessId, nil
		},
		openSystemProcess: openDesktopControlSystemProcess,
	})
}

func openDesktopControlSystemProcess(pid uint32) (func(), error) {
	process, err := windows.OpenProcess(desktopControlProcessQueryAccess, false, pid)
	if err != nil {
		return nil, err
	}
	verified := false
	defer func() {
		if !verified {
			_ = windows.CloseHandle(process)
		}
	}()
	var token windows.Token
	if tokenErr := windows.OpenProcessToken(process, desktopControlTokenQueryAccess, &token); tokenErr != nil {
		return nil, tokenErr
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil, fmt.Errorf("desktop control service process is not LocalSystem")
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(process, &exitCode); err != nil {
		return nil, err
	}
	const stillActive = 259
	if exitCode != stillActive {
		return nil, fmt.Errorf("desktop control service process has exited")
	}
	verified = true
	return func() { _ = windows.CloseHandle(process) }, nil
}

func ListenDesktopControlPipe() (net.Listener, error) {
	userSID, err := installedControlUserSID()
	if err != nil {
		return nil, err
	}
	if err := allowDesktopControlIdentityQueries(userSID); err != nil {
		return nil, fmt.Errorf("prepare desktop control server identity access: %w", err)
	}
	return listenDesktopControlPipe(desktopControlPipeName, userSID)
}

func listenDesktopControlPipe(name string, userSID *windows.SID) (net.Listener, error) {
	sddl := desktopControlPipeSDDL(userSID.String())
	// go-winio sets PIPE_REJECT_REMOTE_CLIENTS on every pipe instance.
	// Its first handle uses FILE_CREATE and remains open for the listener's
	// lifetime: an existing pipe name is rejected, never joined or replaced.
	return winio.ListenPipe(name, &winio.PipeConfig{SecurityDescriptor: sddl})
}
