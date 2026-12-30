package sessionapi

import (
	"context"
	"errors"
	"time"

	"core/log"
)

const (
	// The network is often not up yet when the service starts at boot, so a
	// restore that cannot reach its source is retried for a short window.
	restoreRetryInterval = 10 * time.Second
	restoreRetryWindow   = 2 * time.Minute

	// SubscriptionUnreachableMessage is shown in the snapshot when the startup
	// restore ran out of retries because the subscription server did not answer.
	SubscriptionUnreachableMessage = "Could not reach the subscription server"
)

// errRestoreLoad marks a restore that failed while loading its saved source,
// before any connection attempt exists. A started connection is owned by the
// session's ordinary failure handling and is never retried here.
var errRestoreLoad = errors.New("saved source could not be loaded")

// restoreClock is replaced by tests so the window runs without real waiting.
type restoreClock struct {
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

var realRestoreClock = restoreClock{now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}}

// PrepareRestoreAtServiceStart fixes the user-intent epoch now, before the
// control channel accepts commands, and returns the restore to run afterwards.
// A Configure, Start or Stop accepted in between supersedes the restore.
//
// The restore shares one budget for transient startup recovery and unreachable sources, retrying every
// restoreRetryInterval for restoreRetryWindow. It stops at once on success, on
// a final failure (nothing saved, activation disabled, configuration or saved
// selection unusable), and when the user acts or the restore is canceled. A failed connection attempt is not
// retried here; the session's ordinary failure handling owns it. When the
// window runs out, or a final failure other than "nothing saved" occurs, the
// error becomes the idle session's last failure, shown in the snapshot until
// the next Start.
func (m *Manager) PrepareRestoreAtServiceStart() func(context.Context) error {
	return m.prepareRestoreAtServiceStart(realRestoreClock)
}

func (m *Manager) prepareRestoreAtServiceStart(clock restoreClock) func(context.Context) error {
	s := m.session
	s.mu.Lock()
	if err := s.startupCleanupErrorLocked(); err != nil && !s.retryStartupRecovery {
		s.mu.Unlock()
		return func(context.Context) error { return err }
	}
	epoch := s.restoreEpoch
	s.serviceRestorePending = true
	s.mu.Unlock()
	return func(ctx context.Context) error {
		defer func() {
			s.mu.Lock()
			s.serviceRestorePending = false
			s.mu.Unlock()
		}()
		_, err := m.restoreWithRetries(ctx, epoch, clock)
		return err
	}
}

type serviceStartupRestoreKey struct{}

// IsServiceStartupRestore reports whether network acquisition belongs to
// the saved activation restored when the service started.
func IsServiceStartupRestore(ctx context.Context) bool {
	return ctx.Value(serviceStartupRestoreKey{}) == true
}

func (m *Manager) restoreWithRetries(ctx context.Context, epoch uint64, clock restoreClock) (StartResult, error) {
	ctx = context.WithValue(ctx, serviceStartupRestoreKey{}, true)
	deadline := clock.now().Add(restoreRetryWindow)
	if err := m.retryStartupRecovery(ctx, epoch, clock, deadline); err != nil {
		return StartResult{}, err
	}
	for attempt := 1; ; attempt++ {
		result, err := m.restoreAttempt(ctx, true, &epoch)
		if err == nil {
			return result, nil
		}
		retry := errors.Is(err, errRestoreLoad) && ctx.Err() == nil && isUnreachableLoad(err)
		if !retry || clock.now().Add(restoreRetryInterval).After(deadline) {
			log.Error("sessionapi", "automatic restore failed", map[string]any{"attempts": attempt, "failure_code": string(CodeOf(err))})
			m.reportStartupRestoreFailure(ctx, epoch, err)
			return result, err
		}
		if sleepErr := clock.sleep(ctx, restoreRetryInterval); sleepErr != nil {
			return result, errors.Join(err, sleepErr)
		}
	}
}

func isUnreachableLoad(err error) bool {
	return CodeOf(err) != FailureCleanup && errors.Is(err, errSourceUnreachable)
}

// reportStartupRestoreFailure shows a failed restore in the idle session's
// last failure, the field the snapshot already reports before the first Start.
// It is skipped when the user acted meanwhile, when a failure is already
// shown, when the restore itself was canceled, and for "nothing saved", which
// is the normal state of a fresh install.
func (m *Manager) reportStartupRestoreFailure(ctx context.Context, epoch uint64, err error) {
	code := CodeOf(err)
	if code == FailureNotConfigured || ctx.Err() != nil {
		return
	}
	text := "automatic restore failed: " + errorMessage(err)
	var domain *Error
	if errors.As(err, &domain) {
		text = "automatic restore failed: " + domain.Message
	}
	if isUnreachableLoad(err) {
		code, text = FailurePlatform, SubscriptionUnreachableMessage
	}
	s := m.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restoreEpoch != epoch || s.closing || s.vpnActive || s.lastFailure != "" || s.pending != nil {
		return
	}
	s.explicitStopRequested = false
	s.lastFailure, s.lastFailureMessage = code, text
	m.appendLocked(s)
}

func canRetryStartupRecovery(err error) bool {
	var temporary interface{ RetryStartupRecovery() bool }
	return errors.As(err, &temporary) && temporary.RetryStartupRecovery()
}

// The initial Recover ran before opening the control pipe. Share the remaining
// retry window with subscription loading and never fetch until recovery succeeds.
func (m *Manager) retryStartupRecovery(ctx context.Context, epoch uint64, clock restoreClock, deadline time.Time) error {
	s := m.session
	s.mu.Lock()
	pending := s.retryStartupRecovery && s.protectionCleanupPending && s.startupFailure != nil
	s.mu.Unlock()
	for pending {
		if clock.now().Add(restoreRetryInterval).After(deadline) {
			return failure(FailureCleanup, "Stop to clean up the previous protection request")
		}
		if err := clock.sleep(ctx, restoreRetryInterval); err != nil {
			return err
		}
		if clock.now().After(deadline) {
			return failure(FailureCleanup, "Stop to clean up the previous protection request")
		}
		var err error
		pending, err = m.retryRecoveryOnce(ctx, epoch)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) retryRecoveryOnce(ctx context.Context, epoch uint64) (bool, error) {
	s := m.session
	s.mu.Lock()
	if ctx.Err() != nil || s.restoreEpoch != epoch || s.closing || s.protectionSetup != nil || !s.protectionCleanupPending || !s.retryStartupRecovery {
		s.mu.Unlock()
		return false, failure(FailureConflict, "automatic startup was superseded")
	}
	request, cancel := context.WithCancel(ctx)
	setup := &protectionPreparation{cancel: cancel}
	s.protectionSetup = setup
	s.cleanupDone = false
	m.appendLocked(s)
	s.mu.Unlock()

	retained, err := m.protection.Recover(request)
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryStartupRecovery = canRetryStartupRecovery(err)
	if err == nil && setup.cleanup == nil {
		s.startupFailure = nil
		s.lastFailure, s.lastFailureMessage = "", ""
	}
	if finishErr := m.finishProtectionSetupLocked(s, setup, epoch, retained, err); finishErr != nil {
		return false, finishErr
	}
	if err != nil && !s.retryStartupRecovery {
		return false, s.startupCleanupErrorLocked()
	}
	return s.retryStartupRecovery, ctx.Err()
}
