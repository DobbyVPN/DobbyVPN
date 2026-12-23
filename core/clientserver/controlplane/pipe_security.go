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

const desktopControlSystemSID = "S-1-5-18"

var errDesktopControlServiceNotInstalled = errors.New("desktop control service is not installed")

// desktopControlServerProbe is the portable boundary for identity policy.
// servicePID returns errDesktopControlServiceNotInstalled only when OpenService
// reports ERROR_SERVICE_DOES_NOT_EXIST; all other failures are indeterminate.
type desktopControlServerProbe struct {
	callerSID         string
	pipeOwner         func() (sid string, defaulted bool, err error)
	pipePID           func() (uint32, error)
	servicePID        func() (uint32, error)
	openDirectProcess func(uint32) (release func(), err error)
}

func desktopControlSIDEqual(left, right string) bool {
	return left != "" && strings.EqualFold(left, right)
}

// authenticateDesktopControlServer verifies the connected named-pipe instance
// before the client may send or receive application bytes. A registered SCM
// service is authoritative; direct normal mode is allowed only after confirmed
// absence of the service registration.
func authenticateDesktopControlServer(probe desktopControlServerProbe) error {
	if probe.pipeOwner == nil || probe.pipePID == nil || probe.servicePID == nil {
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

	servicePID, serviceErr := probe.servicePID()
	if serviceErr == nil {
		return verifyRegisteredDesktopControlServer(probe, owner, pid, servicePID)
	}
	if !errors.Is(serviceErr, errDesktopControlServiceNotInstalled) {
		return fmt.Errorf("query desktop control service: %w", serviceErr)
	}
	return verifyDirectDesktopControlServer(probe, owner, pid)
}

func verifyRegisteredDesktopControlServer(probe desktopControlServerProbe, owner string, pipePID, servicePID uint32) error {
	if servicePID == 0 {
		return errors.New("desktop control service is not running in its own process")
	}
	if !desktopControlSIDEqual(owner, desktopControlSystemSID) {
		return errors.New("desktop control service pipe is not owned by LocalSystem")
	}
	if servicePID != pipePID {
		return errors.New("desktop control pipe server does not match the running service")
	}
	currentServicePID, err := probe.servicePID()
	if err != nil {
		if errors.Is(err, errDesktopControlServiceNotInstalled) {
			return errors.New("desktop control service disappeared during authentication")
		}
		return fmt.Errorf("recheck desktop control service: %w", err)
	}
	if currentServicePID == 0 || currentServicePID != pipePID {
		return errors.New("desktop control service changed during authentication")
	}
	currentPipePID, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("recheck desktop control pipe server: %w", err)
	}
	if currentPipePID != pipePID {
		return errors.New("desktop control pipe server changed during authentication")
	}
	return nil
}

func verifyDirectDesktopControlServer(probe desktopControlServerProbe, owner string, pipePID uint32) error {
	if !desktopControlSIDEqual(owner, desktopControlSystemSID) &&
		!desktopControlSIDEqual(owner, probe.callerSID) {
		return errors.New("desktop control direct pipe owner is not authorized")
	}
	if probe.openDirectProcess == nil {
		return errors.New("desktop control direct process verifier is unavailable")
	}
	release, err := probe.openDirectProcess(pipePID)
	if err != nil {
		return fmt.Errorf("verify desktop control direct server process: %w", err)
	}
	if release != nil {
		defer release()
	}
	if _, err := probe.servicePID(); !errors.Is(err, errDesktopControlServiceNotInstalled) {
		if err == nil {
			return errors.New("desktop control service appeared during authentication")
		}
		return fmt.Errorf("recheck desktop control service absence: %w", err)
	}
	currentPipePID, err := probe.pipePID()
	if err != nil {
		return fmt.Errorf("recheck desktop control direct pipe server: %w", err)
	}
	if currentPipePID != pipePID {
		return errors.New("desktop control direct pipe server changed during authentication")
	}
	return nil
}

// dialAuthenticatedDesktopControl closes a connection if server verification
// fails, without reading or writing application bytes.
func dialAuthenticatedDesktopControl(ctx context.Context, dial func(context.Context) (net.Conn, error), verify func(net.Conn) error) (net.Conn, error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	if verify == nil {
		_ = conn.Close()
		return nil, errors.New("desktop control server verifier is unavailable")
	}
	if err := verify(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
