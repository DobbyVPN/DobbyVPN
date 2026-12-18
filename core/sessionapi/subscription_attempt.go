package sessionapi

import (
	"encoding/hex"
	"slices"
)

const (
	subscriptionAttemptLimit    = 32
	subscriptionAttemptReserved = "reserved"
)

// SubscriptionAttempt is a process-local receipt for one explicitly reserved manual load.
// The status carries no URL or profiles. A fresh Snapshot must still confirm the inventory.
type SubscriptionAttempt struct {
	State    string
	Digest   string
	Sequence uint64
	Err      error
}

type subscriptionAttemptRecord struct {
	id     string
	result SubscriptionAttempt
}

func validSubscriptionAttemptID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// ReserveSubscriptionAttempt admits an identity but does not start a fetch.
func (m *Manager) ReserveSubscriptionAttempt(sessionID, id string) error {
	if sessionID == "" || !validSubscriptionAttemptID(id) {
		return failure(FailureInvalidArgument, "invalid subscription attempt identity")
	}
	s, err := m.get(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.subscriptionAttempts, func(r *subscriptionAttemptRecord) bool { return r.id == id }) {
		return failure(FailureConflict, "subscription attempt already exists")
	}
	if len(s.subscriptionAttempts) >= subscriptionAttemptLimit {
		i := slices.IndexFunc(s.subscriptionAttempts, func(r *subscriptionAttemptRecord) bool {
			return r.result.State != "running"
		})
		if i < 0 {
			return failure(FailureConflict, "subscription attempts are busy")
		}
		s.subscriptionAttempts = slices.Delete(s.subscriptionAttempts, i, i+1)
	}
	s.subscriptionAttempts = append(s.subscriptionAttempts, &subscriptionAttemptRecord{id: id,
		result: SubscriptionAttempt{State: subscriptionAttemptReserved}})
	return nil
}

// RunSubscriptionAttempt starts only a still-reserved identity. A duplicate
// request must never execute the numbered operation a second time.
func (m *Manager) RunSubscriptionAttempt(sessionID, id string, run func() (ConfigureResult, error)) (ConfigureResult, error) {
	if sessionID == "" || !validSubscriptionAttemptID(id) {
		return ConfigureResult{}, failure(FailureInvalidArgument, "invalid subscription attempt identity")
	}
	s, err := m.get(sessionID)
	if err != nil {
		return ConfigureResult{}, err
	}
	s.mu.Lock()
	i := slices.IndexFunc(s.subscriptionAttempts, func(r *subscriptionAttemptRecord) bool { return r.id == id })
	if i < 0 || s.subscriptionAttempts[i].result.State != subscriptionAttemptReserved {
		s.mu.Unlock()
		return ConfigureResult{}, failure(FailureConflict, "subscription attempt is no longer reserved")
	}
	record := s.subscriptionAttempts[i]
	record.result.State = "running"
	s.mu.Unlock()

	result, runErr := run()
	s.mu.Lock()
	record.result = SubscriptionAttempt{State: "succeeded", Digest: result.Digest, Sequence: result.Sequence}
	if runErr != nil {
		record.result = SubscriptionAttempt{State: "failed", Err: runErr}
	}
	s.mu.Unlock()
	return result, runErr
}

// SubscriptionAttemptStatus settles an unused reservation atomically. If the
// command arrives after this query, it cannot turn that unknown into a fetch.
func (m *Manager) SubscriptionAttemptStatus(sessionID, id string) SubscriptionAttempt {
	unknown := SubscriptionAttempt{State: "unknown"}
	if sessionID == "" || !validSubscriptionAttemptID(id) {
		return unknown
	}
	s, err := m.get(sessionID)
	if err != nil {
		return unknown
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.subscriptionAttempts, func(r *subscriptionAttemptRecord) bool { return r.id == id })
	if i < 0 {
		return unknown
	}
	if s.subscriptionAttempts[i].result.State == subscriptionAttemptReserved {
		s.subscriptionAttempts[i].result = unknown
	}
	return s.subscriptionAttempts[i].result
}
