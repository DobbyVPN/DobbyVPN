//go:build windows

package controlplane

import (
	"context"
	"fmt"
	"net"
	"runtime"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const desktopControlPipeName = `\\.\pipe\DobbyVPN.Control`

var peekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// DesktopControlPeerConnected probes the specific pipe without consuming or
// sending bytes. go-winio opens the server handle for overlapped I/O, and the
// control handler owns and keeps the handle open until the command returns.
func DesktopControlPeerConnected(conn net.Conn) bool {
	pipe, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	result, _, _ := peekNamedPipe.Call(pipe.Fd(), 0, 0, 0, 0, 0)
	runtime.KeepAlive(conn)
	return result != 0
}

// DesktopControlPipeName returns the fixed native desktop endpoint.
func DesktopControlPipeName() string {
	return desktopControlPipeName
}

func DialDesktopControl(ctx context.Context) (net.Conn, error) {
	return dialDesktopControlPipe(ctx, DesktopControlPipeName())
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
	if userSID == nil {
		return nil, fmt.Errorf("desktop control installed-user SID is unavailable")
	}
	creatorSID, err := desktopControlCreatorSID()
	if err != nil {
		return nil, fmt.Errorf("resolve desktop control pipe owner: %w", err)
	}
	// go-winio sets PIPE_REJECT_REMOTE_CLIENTS on every pipe instance.
	return winio.ListenPipe(name, &winio.PipeConfig{
		SecurityDescriptor: desktopControlPipeSDDL(creatorSID, userSID.String()),
	})
}

func desktopControlPipeSDDL(creatorSID, installedUserSID string) string {
	userAccess := desktopControlClientAccess
	instanceACE := ""
	if !desktopControlSIDEqual(creatorSID, desktopControlSystemSID) {
		if desktopControlSIDEqual(creatorSID, installedUserSID) {
			// Direct normal mode runs the server as this user; it needs to create
			// additional pipe instances. Installed service clients never need it.
			userAccess |= desktopControlPipeInstanceAccess
		} else {
			instanceACE = fmt.Sprintf("(A;;0x%08x;;;%s)", desktopControlPipeInstanceAccess, creatorSID)
		}
	}
	return fmt.Sprintf("O:%sD:P(A;;GA;;;SY)(A;;0x%08x;;;%s)%s",
		creatorSID, userAccess, installedUserSID, instanceACE)
}
