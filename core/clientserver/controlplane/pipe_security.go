package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// FILE_GENERIC_READ | FILE_GENERIC_WRITE, excluding FILE_CREATE_PIPE_INSTANCE
// (FILE_APPEND_DATA). Both clients must use this exact mask.
const desktopControlClientAccess uint32 = 0x0012019b
const desktopControlPipeInstanceAccess uint32 = 0x00000004

const desktopControlSystemSID = "S-1-5-18"

// The installed user needs only these rights to verify the service process.
// Never grant token duplication/impersonation or process modification rights.
const (
	desktopControlProcessQueryAccess uint32 = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	desktopControlTokenQueryAccess   uint32 = 0x0008 // TOKEN_QUERY
)

// desktopControlServerProcess is the authenticated server identity pinned by
// the client while the pipe owner and PID are rechecked.
type desktopControlServerProcess struct {
	sid        string
	checkAlive func() error
	release    func()
}

// desktopControlServerProbe is the portable boundary for server identity
// policy. The pipe owner comes from the connected pipe object, and the server
// process supplies its token SID and expected image path.
type desktopControlServerProbe struct {
	callerSID         string
	pipeOwner         func() (sid string, defaulted bool, err error)
	pipePID           func() (uint32, error)
	openServerProcess func(uint32) (*desktopControlServerProcess, error)
}

func desktopControlSIDEqual(left, right string) bool {
	return left != "" && strings.EqualFold(left, right)
}

func authenticateDesktopControlServerSID(owner, processSID, callerSID string) error {
	if processSID == "" {
		return errors.New("desktop control server process SID is unavailable")
	}
	if !desktopControlSIDEqual(owner, processSID) {
		return errors.New("desktop control pipe owner does not match the server process")
	}
	if !desktopControlSIDEqual(processSID, desktopControlSystemSID) &&
		!desktopControlSIDEqual(processSID, callerSID) {
		return errors.New("desktop control server process identity is not authorized")
	}
	return nil
}

// authenticateDesktopControlServer verifies the connected named-pipe server
// before the client may send or receive application bytes. The pipe owner must
// match the server process token, and only LocalSystem (installed service) or
// the calling user (direct normal mode) is authorized.
func authenticateDesktopControlServer(probe desktopControlServerProbe) error {
	if probe.pipeOwner == nil || probe.pipePID == nil || probe.openServerProcess == nil {
		return errors.New("desktop control server identity probes are unavailable")
	}
	owner, defaulted, err := probe.pipeOwner()
	if err != nil {
		return fmt.Errorf("query desktop control pipe owner: %w", err)
	}
	if owner == "" || defaulted {
		return errors.New("desktop control pipe owner is unavailable")
	}
	pid, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("query desktop control pipe server: %w", err)
	}
	if pid == 0 {
		return errors.New("desktop control pipe server PID is unavailable")
	}

	process, err := probe.openServerProcess(pid)
	if err != nil {
		return fmt.Errorf("verify desktop control server process: %w", err)
	}
	if process == nil {
		return errors.New("desktop control server process identity is unavailable")
	}
	if process.release != nil {
		defer process.release()
	}
	if identityErr := authenticateDesktopControlServerSID(owner, process.sid, probe.callerSID); identityErr != nil {
		return identityErr
	}
	if process.checkAlive != nil {
		if aliveErr := process.checkAlive(); aliveErr != nil {
			return fmt.Errorf("desktop control server process is not active: %w", aliveErr)
		}
	}
	currentPipePID, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("recheck desktop control pipe server: %w", err)
	}
	if currentPipePID != pid {
		return errors.New("desktop control pipe server changed during authentication")
	}
	if process.checkAlive != nil {
		if aliveErr := process.checkAlive(); aliveErr != nil {
			return fmt.Errorf("desktop control server process exited during authentication: %w", aliveErr)
		}
	}
	return nil
}

// DesktopControlVerificationError marks failures after a control endpoint
// opened, while authenticating its server before application bytes are sent.
type DesktopControlVerificationError struct{ Err error }

func (e *DesktopControlVerificationError) Error() string { return e.Err.Error() }

func (e *DesktopControlVerificationError) Unwrap() error { return e.Err }

// dialAuthenticatedDesktopControl closes a connection if server verification
// fails, without reading or writing application bytes.
func dialAuthenticatedDesktopControl(ctx context.Context, dial func(context.Context) (net.Conn, error), verify func(net.Conn) error) (net.Conn, error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	if verify == nil {
		_ = conn.Close()
		return nil, &DesktopControlVerificationError{
			Err: errors.New("desktop control server verifier is unavailable"),
		}
	}
	if err := verify(conn); err != nil {
		_ = conn.Close()
		return nil, &DesktopControlVerificationError{Err: err}
	}
	return conn, nil
}
