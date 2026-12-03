package controlplane

import (
	"context"
	"fmt"
	"net"
)

// FILE_GENERIC_READ | FILE_GENERIC_WRITE, excluding FILE_CREATE_PIPE_INSTANCE
// (also named FILE_APPEND_DATA). Clients must request this same specific mask:
// GENERIC_WRITE would require the server-instance permission again.
const desktopControlClientAccess uint32 = 0x0012019b

// The installed user needs only these rights to authenticate the service.
// Never grant token duplication/impersonation or process modification rights.
const (
	desktopControlProcessQueryAccess uint32 = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	desktopControlTokenQueryAccess   uint32 = 0x0008 // TOKEN_QUERY
)

func desktopControlPipeSDDL(userSID string) string {
	return fmt.Sprintf("O:SYG:SYD:P(A;;GA;;;SY)(A;;0x%08x;;;%s)", desktopControlClientAccess, userSID)
}

// Keep the policy independent of Windows syscalls so all failure paths can be
// exercised on any host. openSystemProcess must verify a live LocalSystem
// process and retain its handle until the returned cleanup function is called.
type desktopControlServerProbe struct {
	pipePID           func() (uint32, error)
	servicePID        func() (uint32, error)
	openSystemProcess func(uint32) (func(), error)
}

func authenticateDesktopControlServer(probe desktopControlServerProbe) error {
	pid, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("query desktop control pipe server: %w", err)
	}
	if pid == 0 {
		return fmt.Errorf("desktop control pipe server PID is unavailable")
	}
	servicePID, err := probe.servicePID()
	if err != nil {
		return fmt.Errorf("query desktop control service: %w", err)
	}
	if servicePID == 0 || servicePID != pid {
		return fmt.Errorf("desktop control pipe server does not match the running service")
	}
	release, err := probe.openSystemProcess(pid)
	if err != nil {
		return fmt.Errorf("verify desktop control service process: %w", err)
	}
	defer release()
	// Recheck both identities with the process handle pinned. An upgrade or
	// restart during verification must fail closed, never authorize a new PID.
	currentServicePID, err := probe.servicePID()
	if err != nil {
		return fmt.Errorf("recheck desktop control service: %w", err)
	}
	if currentServicePID != pid {
		return fmt.Errorf("desktop control service changed during authentication")
	}
	currentPipePID, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("recheck desktop control pipe server: %w", err)
	}
	if currentPipePID != pid {
		return fmt.Errorf("desktop control pipe server changed during authentication")
	}
	return nil
}

// Only an authenticated connection may reach the JSON client, which can then
// send configuration or consume snapshots. Rejected connections are closed
// without reading or writing any application bytes.
func dialAuthenticatedDesktopControl(ctx context.Context, dial func(context.Context) (net.Conn, error), verify func(net.Conn) error) (net.Conn, error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	if err := verify(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
