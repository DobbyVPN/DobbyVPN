package sessionapi

import (
	"context"
	"errors"
)

// RestoreMobile owns a single bounded restoration window. Manual commands and
// OS teardown cancel both its fetch and its backoff before replacing intent.
func (m *Manager) RestoreMobile(ctx context.Context, onlyPreviouslyEnabled bool) (StartResult, error) {
	return m.restoreMobile(ctx, onlyPreviouslyEnabled, realRestoreClock)
}

func (s *session) cancelMobileRestoreLocked() {
	if s.mobileRestoreCancel != nil {
		s.mobileRestoreCancel()
	}
}

func (m *Manager) restoreMobile(ctx context.Context, onlyPreviouslyEnabled bool, clock restoreClock) (StartResult, error) {
	s := m.session
	s.mu.Lock()
	if s.closing || s.mobileRestoreCancel != nil {
		s.mu.Unlock()
		return StartResult{}, failure(FailureConflict, "mobile restore is already running or shutting down")
	}
	ctx, cancel := context.WithCancel(ctx)
	epoch := s.restoreEpoch
	wake := make(chan struct{}, 1)
	s.mobileRestoreCancel, s.mobileRestoreWake = cancel, wake
	s.serviceRestorePending = true
	// Expose an actionable Stop fence even while the first source fetch waits.
	if s.generation == 0 {
		s.generation++
	}
	m.appendLocked(s)
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		s.mobileRestoreCancel, s.mobileRestoreWake = nil, nil
		s.serviceRestorePending = false
		m.appendLocked(s)
		s.mu.Unlock()
	}()
	deadline := clock.now().Add(restoreRetryWindow)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return StartResult{}, failureWithCause(FailureCanceled, "mobile restore canceled", err)
		}
		result, err := m.restoreAttempt(ctx, onlyPreviouslyEnabled, &epoch)
		if err == nil {
			return result, nil
		}
		retry := errors.Is(err, errRestoreLoad) && isUnreachableLoad(err) || CodeOf(err) == FailureNetworkUnavailable
		delay := autoRetryDelay(attempt)
		if ctx.Err() != nil {
			return result, failureWithCause(FailureCanceled, "mobile restore canceled", ctx.Err())
		}
		if !retry || clock.now().Add(delay).After(deadline) {
			return result, err
		}
		// The timer is canceled and joined when connectivity wakes this backoff.
		sleepCtx, stop := context.WithCancel(ctx)
		slept := make(chan error, 1)
		go func() { slept <- clock.sleep(sleepCtx, delay) }()
		select {
		case sleepErr := <-slept:
			stop()
			if sleepErr != nil {
				return result, failureWithCause(FailureCanceled, "mobile restore canceled", sleepErr)
			}
		case <-wake:
			stop()
			<-slept
		case <-ctx.Done():
			stop()
			<-slept
			return result, failureWithCause(FailureCanceled, "mobile restore canceled", ctx.Err())
		}
	}
}
