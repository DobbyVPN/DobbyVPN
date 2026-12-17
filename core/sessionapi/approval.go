package sessionapi

import (
	"context"
	"sync"
)

// ApprovalKind identifies an outstanding native authorization operation.
type ApprovalKind string

const (
	ApprovalSystemExtension ApprovalKind = "system_extension"
	ApprovalContentFilter   ApprovalKind = "content_filter"
)

// PendingApproval is advisory progress within one network acquisition.
type PendingApproval struct{ Kind ApprovalKind }

type approvalReporterKey struct{}
type approvalReporter func(*PendingApproval)

// ReportPendingApproval publishes acquisition progress when ctx belongs to a
// manager network acquisition. Nil clears the advisory; other contexts are inert.
func ReportPendingApproval(ctx context.Context, pending *PendingApproval) {
	if report, ok := ctx.Value(approvalReporterKey{}).(approvalReporter); ok {
		report(pending)
	}
}

func clonePendingApproval(in *PendingApproval) *PendingApproval {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func validPendingApproval(pending *PendingApproval) bool {
	return pending == nil || pending.Kind == ApprovalSystemExtension || pending.Kind == ApprovalContentFilter
}

func samePendingApproval(left, right *PendingApproval) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Kind == right.Kind
}

// acquisitionApprovalLocked captures identity while s.mu is held. Retirement is
// deliberately independent of cancellation so canceled work still clears itself.
func (m *Manager) acquisitionApprovalLocked(ctx context.Context, s *session) (acquisitionCtx context.Context, retire func()) {
	id, attempt, network, activation, work := s.id, s.generation, s.networkGeneration, s.activationID, s.networkLedger
	retired := false
	matches := func() bool {
		return s.id == id && s.generation == attempt && s.networkGeneration == network && s.activationID == activation && s.networkLedger == work
	}
	var mailbox sync.Mutex
	var latest ApprovalKind
	dirty := false
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	report := approvalReporter(func(pending *PendingApproval) {
		if !validPendingApproval(pending) {
			return
		}
		kind := ApprovalKind("")
		if pending != nil {
			kind = pending.Kind
		}
		select {
		case <-done:
			return
		default:
		}
		mailbox.Lock()
		latest, dirty = kind, true
		mailbox.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-wake:
			}
			s.mu.Lock()
			if retired || !matches() || s.stopRequested || s.closing || ctx.Err() != nil || (s.state != StateProbing && s.state != StatePreparing) {
				s.mu.Unlock()
				return
			}
			mailbox.Lock()
			if !dirty {
				mailbox.Unlock()
				s.mu.Unlock()
				continue
			}
			kind := latest
			dirty = false
			mailbox.Unlock()
			var target *PendingApproval
			if kind != "" {
				target = &PendingApproval{Kind: kind}
			}
			if !samePendingApproval(target, s.pendingApproval) {
				s.pendingApproval = target
				m.appendLocked(s)
			}
			s.mu.Unlock()
		}
	}()
	retire = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if retired {
			return
		}
		retired = true
		close(done)
		if matches() && s.pendingApproval != nil {
			s.pendingApproval = nil
			m.appendLocked(s)
		}
	}
	return context.WithValue(ctx, approvalReporterKey{}, report), retire
}
