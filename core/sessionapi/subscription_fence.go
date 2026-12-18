package sessionapi

import "context"

type subscriptionFenceKey uint8

const (
	subscriptionOperationKey subscriptionFenceKey = iota
	subscriptionPathKey
	subscriptionPeerKey
)

// WithSubscriptionOperation binds an Android manual request to the editor operation that admitted it.
func WithSubscriptionOperation(ctx context.Context, operation int64) context.Context {
	return context.WithValue(ctx, subscriptionOperationKey, operation)
}

// WithSubscriptionPath binds a provider command to the path observed before it was dispatched.
func WithSubscriptionPath(ctx context.Context, revision int64) context.Context {
	return context.WithValue(ctx, subscriptionPathKey, revision)
}

// WithSubscriptionPeer binds an edited desktop refresh to its one-request connection.
func WithSubscriptionPeer(ctx context.Context, connected func() bool) context.Context {
	return context.WithValue(ctx, subscriptionPeerKey, connected)
}

func subscriptionPeerConnected(ctx context.Context) bool {
	connected, _ := ctx.Value(subscriptionPeerKey).(func() bool)
	return connected == nil || connected()
}

// BeginSubscriptionOperation registers the editor's identity before its worker can issue JNI.
func (m *Manager) BeginSubscriptionOperation(sessionID string, operation int64) bool {
	if sessionID == "" || operation <= 0 {
		return false
	}
	s, err := m.get(sessionID)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Refresh is application work. After the provider's resources are
	// released it can run while Start remains fenced until service Resume.
	if s.cleanupFailed || (s.closing && (!s.cleanupDone || s.protectionSetup != nil)) || s.activeSubscriptionOperation != 0 {
		return false
	}
	s.activeSubscriptionOperation = operation
	s.operationPathRevision = s.subscriptionPathRevision
	return true
}

// EndSubscriptionOperation invalidates only the matching editor operation.
func (m *Manager) EndSubscriptionOperation(sessionID string, operation int64) {
	if sessionID == "" || operation <= 0 {
		return
	}
	s, err := m.get(sessionID)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeSubscriptionOperation == operation {
		s.activeSubscriptionOperation = 0
		s.operationPathRevision = 0
		if s.loadingSubscriptionOperation == operation {
			s.cancelRefreshLocked()
		}
	}
}

// SubscriptionPathRevision is a process-local fence for the provider's observed path.
func (m *Manager) SubscriptionPathRevision() int64 {
	s := m.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscriptionPathRevision
}

func (s *session) validateSubscriptionFenceLocked(ctx context.Context) error {
	if !subscriptionPeerConnected(ctx) {
		return failure(FailureConflict, "subscription refresh was superseded")
	}
	if operation, fenced := ctx.Value(subscriptionOperationKey).(int64); fenced {
		if operation <= 0 || operation != s.activeSubscriptionOperation {
			return failure(FailureConflict, "subscription refresh was superseded")
		}
		if s.operationPathRevision != s.subscriptionPathRevision {
			return failure(FailureConflict, "network or session changed during refresh")
		}
	}
	if revision, fenced := ctx.Value(subscriptionPathKey).(int64); fenced && revision != s.subscriptionPathRevision {
		return failure(FailureConflict, "network or session changed during refresh")
	}
	return nil
}

func (s *session) beginSubscriptionFetchLocked(ctx context.Context) (context.Context, context.CancelFunc) {
	fetch, cancel := context.WithCancel(ctx)
	s.cancelRefresh = cancel
	s.loadingSubscriptionOperation, _ = ctx.Value(subscriptionOperationKey).(int64)
	return fetch, cancel
}

func (s *session) finishSubscriptionFetchLocked() {
	s.cancelRefresh = nil
	s.loadingSubscriptionOperation = 0
}
