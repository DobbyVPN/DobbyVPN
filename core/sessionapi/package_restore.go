package sessionapi

import (
	"context"
	"errors"
)

type androidRestoreRequest struct {
	generation uint64
	epoch      uint64
	cancel     context.CancelFunc
}

// PreparePackageRestore admits one Android package-replacement request using
// Go's saved activation. It reserves a generation so Stop works even before
// the VPN service reaches Restore or has a tunnel to release.
func (m *Manager) PreparePackageRestore(ctx context.Context) (StartResult, error) {
	s := m.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.androidRestore != nil || s.systemRestores != 0 || configurationBlocked(s) || s.vpnActive {
		return StartResult{}, nil
	}
	store, ok := m.sourceStore.(ActivationStore)
	if !ok {
		return StartResult{}, failure(FailureNotConfigured, "automatic startup storage is unavailable")
	}
	raw, err := store.LoadActivation(ctx)
	if err != nil {
		return StartResult{}, failureWithCause(FailurePlatform, "saved activation could not be read", err)
	}
	if len(raw) == 0 {
		return StartResult{}, nil
	}
	saved, err := decodeActivation(raw)
	if err != nil || !saved.Enabled {
		return StartResult{}, err
	}
	request := s.reserveAndroidRestoreLocked()
	m.appendLocked(s)
	return StartResult{Generation: request.generation, Sequence: s.sequence}, nil
}

func (s *session) reserveAndroidRestoreLocked() *androidRestoreRequest {
	s.generation++
	request := &androidRestoreRequest{generation: s.generation, epoch: s.restoreEpoch}
	s.androidRestore = request
	return request
}

// RestorePackageUpdate runs the Restore(true) path for the reserved user
// intent. ready is false if Android denies consent or the foreground start.
func (m *Manager) RestorePackageUpdate(ctx context.Context, generation uint64, ready bool) (StartResult, error) {
	s := m.session
	s.mu.Lock()
	request := s.androidRestore
	if request == nil || request.generation != generation || request.cancel != nil {
		s.mu.Unlock()
		return StartResult{}, failure(FailureCanceled, "package update restore is no longer pending")
	}
	ctx, request.cancel = context.WithCancel(ctx)
	s.mu.Unlock()
	return m.runReservedAndroidRestore(ctx, request, true, ready, true)
}

func (m *Manager) runReservedAndroidRestore(ctx context.Context, request *androidRestoreRequest, onlyPreviouslyEnabled, ready, packageUpdate bool) (StartResult, error) {
	s := m.session
	defer request.cancel()

	var result StartResult
	var err error
	if ready {
		result, err = m.restoreAttempt(ctx, onlyPreviouslyEnabled, &request.epoch)
		if packageUpdate && err == nil && result.ActivationID != 0 {
			err = waitForPackageConnection(ctx, s, result.ActivationID)
		}
	} else {
		err = failure(FailurePlatform, "Android could not start VPN restoration after the update")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	superseded := s.androidRestore != request || s.restoreEpoch != request.epoch || s.closing
	if s.androidRestore == request {
		s.androidRestore = nil
		m.appendLocked(s)
	}
	if superseded {
		return StartResult{}, failure(FailureCanceled, "Android VPN restore was superseded")
	}
	// The loader reports its HTTP deadline as CANCELED. This request is
	// still live: the user did not cancel the attempt.
	if ctx.Err() == nil && errors.Is(err, errRestoreLoad) && errors.Is(err, context.DeadlineExceeded) {
		err = failureWithCause(FailurePlatform, "saved VPN configuration timed out", err)
	}
	return result, err
}

func waitForPackageConnection(ctx context.Context, s *session, activation uint64) error {
	for {
		s.mu.Lock()
		current, state, message, changed := s.activationID, s.state, s.lastFailureMessage, s.changed
		stopped := s.stopRequested || s.closing
		s.mu.Unlock()
		switch {
		case stopped || current != activation:
			return failure(FailureCanceled, "package update restore was superseded")
		case state == StateConnected:
			return nil
		case state == StateFailed || state == StateIdle:
			return failureWithCause(FailurePlatform, "VPN reconnection failed after the update", errors.New(message))
		}
		select {
		case <-ctx.Done():
			return failureWithCause(FailureCanceled, "package update restore was canceled", ctx.Err())
		case <-changed:
		}
	}
}

// Called under s.mu. An accepted explicit Stop cancels the subscription load
// as well as preventing a queued start from re-enabling the saved activation.
func (s *session) cancelAndroidRestoreLocked() {
	if request := s.androidRestore; request != nil {
		if request.cancel != nil {
			request.cancel()
		}
		s.androidRestore = nil
	}
}
