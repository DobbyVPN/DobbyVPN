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

type approvalAcquisition struct {
	manager    *Manager
	session    *session
	id         string
	attempt    uint64
	network    uint64
	activation uint64
	work       *ledger
	mailbox    sync.Mutex
	latest     ApprovalKind
	dirty      bool
	wake       chan struct{}
	done       chan struct{}
	retired    bool // guarded by session.mu
}

func (a *approvalAcquisition) matchesLocked() bool {
	s := a.session
	return s.id == a.id && s.generation == a.attempt && s.networkGeneration == a.network && s.activationID == a.activation && s.networkLedger == a.work
}

func (a *approvalAcquisition) report(pending *PendingApproval) {
	if !validPendingApproval(pending) {
		return
	}
	kind := ApprovalKind("")
	if pending != nil {
		kind = pending.Kind
	}
	select {
	case <-a.done:
		return
	default:
	}
	a.mailbox.Lock()
	a.latest, a.dirty = kind, true
	a.mailbox.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *approvalAcquisition) take() (ApprovalKind, bool) {
	a.mailbox.Lock()
	defer a.mailbox.Unlock()
	if !a.dirty {
		return "", false
	}
	a.dirty = false
	return a.latest, true
}

func (a *approvalAcquisition) usableLocked(ctx context.Context) bool {
	s := a.session
	return !a.retired && a.matchesLocked() && !s.stopRequested && !s.closing && ctx.Err() == nil &&
		(s.state == StateProbing || s.state == StatePreparing)
}

func (a *approvalAcquisition) publish(ctx context.Context) {
	s := a.session
	for {
		select {
		case <-a.done:
			return
		case <-ctx.Done():
			return
		case <-a.wake:
		}
		s.mu.Lock()
		if !a.usableLocked(ctx) {
			s.mu.Unlock()
			return
		}
		kind, ok := a.take()
		if !ok {
			s.mu.Unlock()
			continue
		}
		var target *PendingApproval
		if kind != "" {
			target = &PendingApproval{Kind: kind}
		}
		if !samePendingApproval(target, s.pendingApproval) {
			s.pendingApproval = target
			a.manager.appendLocked(s)
		}
		s.mu.Unlock()
	}
}

func (a *approvalAcquisition) retire() {
	s := a.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.retired {
		return
	}
	a.retired = true
	close(a.done)
	if a.matchesLocked() && s.pendingApproval != nil {
		s.pendingApproval = nil
		a.manager.appendLocked(s)
	}
}

// acquisitionApprovalLocked captures identity while s.mu is held. Retirement is
// deliberately independent of cancellation so canceled work still clears itself.
func (m *Manager) acquisitionApprovalLocked(ctx context.Context, s *session) (acquisitionCtx context.Context, retire func()) {
	acquisition := &approvalAcquisition{
		manager:    m,
		session:    s,
		id:         s.id,
		attempt:    s.generation,
		network:    s.networkGeneration,
		activation: s.activationID,
		work:       s.networkLedger,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	go acquisition.publish(ctx)
	return context.WithValue(ctx, approvalReporterKey{}, approvalReporter(acquisition.report)), acquisition.retire
}
