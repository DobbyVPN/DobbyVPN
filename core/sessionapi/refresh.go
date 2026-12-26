package sessionapi

import (
	"context"
	"errors"
	"net"
	"syscall"
)

// RefreshSubscription re-reads only the disconnected session's accepted URL.
// The receipt digest is compared with the caller's digest, including changes
// that leave all displayed profile names intact.
func (m *Manager) RefreshSubscription(ctx context.Context, sessionID string, sequence uint64, digest string) (ConfigureResult, error) {
	if sessionID == "" || digest == "" {
		return ConfigureResult{}, failure(FailureInvalidArgument, "refresh requires a session and configuration digest")
	}
	s, lookupErr := m.get(sessionID)
	if lookupErr != nil {
		return ConfigureResult{}, lookupErr
	}
	s.mu.Lock()
	if err := s.validateRefreshLocked(ctx, sequence, digest); err != nil {
		s.mu.Unlock()
		return ConfigureResult{}, err
	}
	if s.cancelRefresh != nil || s.configurationLoads != 0 {
		s.mu.Unlock()
		return ConfigureResult{}, failure(FailureConflict, "a subscription load is already in progress")
	}
	source := s.loaded.sourceURL
	fetch, cancel := s.beginSubscriptionFetchLocked(ctx)
	s.mu.Unlock()
	defer cancel()

	loaded, parsed, loadErr := loadConfig(fetch, freshSubscriptionLoader(m.loader), []byte(source))

	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishSubscriptionFetchLocked()
	// A loader may return success after cancellation. Recheck under the same
	// lock used to commit, including events that do not advance sequence.
	if err := s.validateRefreshLocked(ctx, sequence, digest); err != nil {
		return ConfigureResult{}, err
	}
	if fetch.Err() != nil {
		return ConfigureResult{}, failure(FailureConflict, "network or session changed during refresh")
	}
	if loadErr != nil {
		return ConfigureResult{}, refreshLoadError(loadErr)
	}
	if loaded.Kind != ConfigSourceURL || loaded.SourceURL != source || loaded.OfflineAcceptedAt != "" {
		return ConfigureResult{}, failure(FailureConflict, "the subscription source changed during refresh")
	}
	if parsed.digest == digest && s.offlineAcceptedAt == "" {
		return ConfigureResult{Digest: digest, Sequence: sequence, Profiles: summaries(s.loaded.profiles), SourceKind: ConfigSourceURL}, nil
	}
	result, err := m.acceptConfigurationLocked(ctx, s, loaded, parsed, configurationAcceptance{})
	if err != nil {
		return ConfigureResult{}, &Error{Code: CodeOf(err), Reason: SubscriptionSaveFailureReason,
			Message: "Could not save the subscription. Saved profiles are still available."}
	}
	return result, nil
}

func (s *session) validateRefreshLocked(ctx context.Context, sequence uint64, digest string) error {
	if err := validateConfigureBeforeLoad(ctx, s, sequence); err != nil {
		return err
	}
	if err := s.disconnectedSubscriptionLocked(); err != nil {
		return err
	}
	if s.loaded.sourceKind != ConfigSourceURL || s.loaded.sourceURL == "" || s.loaded.digest == "" {
		return failure(FailureNotConfigured, "no accepted subscription URL")
	}
	if s.loaded.digest != digest {
		return failure(FailureConflict, "the subscription changed before refresh")
	}
	return s.validateSubscriptionFenceLocked(ctx)
}

func (s *session) disconnectedSubscriptionLocked() error {
	if s.vpnActive || s.restorePendingLocked() || primaryActionLocked(s) != "START" {
		return failure(FailureConflict, "disconnect before refreshing the subscription")
	}
	return nil
}

// SubscriptionPathChanged fences a manual load without disturbing a running VPN.
func (m *Manager) SubscriptionPathChanged() {
	s := m.session
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subscriptionPathRevision++
	s.cancelRefreshLocked()
}

func freshSubscriptionLoader(loader ConfigLoader) ConfigLoader {
	if fresh, ok := loader.(interface{ forRefresh() ConfigLoader }); ok {
		return fresh.forRefresh()
	}
	return loader
}

func (s *session) cancelRefreshLocked() {
	if s.cancelRefresh != nil {
		// Keep the reservation until the outstanding fetch actually returns.
		s.cancelRefresh()
	}
}

// A transport or parser cause can contain the subscription URL or body.
// Return only a safe classification and a short user-facing explanation.
func refreshLoadError(err error) error {
	var networkError net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		return failure(FailureCanceled, "The server took too long to respond. Try again.")
	case errors.Is(err, syscall.ENETDOWN), errors.Is(err, syscall.ENETUNREACH), CodeOf(err) == FailureNoNetwork:
		return failure(FailureNoNetwork, "No internet connection. Saved profiles are still available.")
	case isUnreachableLoad(err):
		return failure(FailureNoNetwork, "Could not reach the subscription server. Check your connection.")
	case CodeOf(err) == FailureMalformedConfig:
		return failure(FailureMalformedConfig, "Invalid subscription. Saved profiles are still available.")
	default:
		return failure(CodeOf(err), "Could not refresh the subscription. Try again.")
	}
}

// SubscriptionSaveFailureReason is additive; callers which only know the old
// PLATFORM_FAILED code can continue handling it the same way.
const SubscriptionSaveFailureReason = "SUBSCRIPTION_SAVE_FAILED"

func withSubscriptionSaveReason(err error) error {
	var failure *Error
	if !errors.As(err, &failure) {
		return err
	}
	classified := *failure
	classified.Reason = SubscriptionSaveFailureReason
	return &classified
}
