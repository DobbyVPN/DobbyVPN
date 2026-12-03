package sessionapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type lifecycleRuntime func(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error)

func (f lifecycleRuntime) Start(ctx context.Context, ref SessionRef, profile RuntimeProfile) (RuntimeLease, error) {
	return f(ctx, ref, profile)
}

type lifecycleLease func(context.Context) error

func (f lifecycleLease) Stop(ctx context.Context) error { return f(ctx) }

// State notifications drive the schedule. The deadline only detects a hang.
func awaitLifecycle(t *testing.T, m *Manager, predicate func(SnapshotResult) bool) SnapshotResult {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		m.session.mu.Lock()
		snapshot, changed := snapshotLocked(m.session), m.session.changed
		m.session.mu.Unlock()
		if predicate(snapshot) {
			return snapshot
		}
		select {
		case <-changed:
		case <-timeout.C:
			t.Fatalf("unexpected snapshot: %+v", snapshot)
		}
	}
}
func receiveLifecycle[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("lifecycle operation hung")
		var zero T
		return zero
	}
}
func quietPublicIP(m *Manager) {
	m.lookupPublicIP = func(context.Context, *http.Client, []string) (string, error) { return "192.0.2.1", nil }
}
func stopLifecycle(t *testing.T, m *Manager, activation uint64) {
	t.Helper()
	snapshot, _ := m.Snapshot(context.Background(), "")
	if _, err := m.StopActivation(context.Background(), snapshot.SessionID, snapshot.Generation, activation); err != nil {
		t.Fatal(err)
	}
	awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.CleanupComplete })
}

func TestSwitchRetiresAutomaticRetryAuthorization(t *testing.T) {
	for _, stopDuringCleanup := range []bool{false, true} {
		t.Run(map[bool]string{false: "connected", true: "cleanup"}[stopDuringCleanup], func(t *testing.T) {
			calls := 0
			cleanupEntered, cleanupRelease := make(chan struct{}), make(chan struct{})
			runtime := lifecycleRuntime(func(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error) {
				calls++ // Starts are serialized by the session worker.
				switch calls {
				case 1:
					return nil, errors.New("temporary probe failure")
				case 2:
					return lifecycleLease(func(context.Context) error { close(cleanupEntered); <-cleanupRelease; return nil }), nil
				default:
					return noopRuntimeLease{}, nil
				}
			})
			m, timers, id := newRetryManager(t, runtime)
			quietPublicIP(m)
			original := startForRetry(t, m, id, StartTarget{Mode: AutoSelect})
			awaitLifecycle(t, m, failedWithRetry)
			_, retry, _ := timers.last()
			retry()
			// CONNECTED is published before the public-IP observation. Wait for
			// that final notification before taking the sequence used by Start.
			connected := awaitLifecycle(t, m, func(s SnapshotResult) bool {
				return s.State == StateConnected && s.PublicIP != nil && s.PublicIP.After.State == PublicIPUnavailable
			})
			if connected.ActivationID != original.ActivationID {
				t.Fatal("automatic retry changed activation")
			}
			switched := startForRetry(t, m, id, StartTarget{Mode: AutoSelect, ReplaceCurrent: true})
			receiveLifecycle(t, cleanupEntered)
			if switched.ActivationID == original.ActivationID {
				t.Fatal("switch reused activation")
			}
			if _, err := m.Stop(context.Background(), id, original.Generation); CodeOf(err) != FailureStaleGeneration {
				t.Fatalf("old retry Stop: %v", err)
			}
			if _, err := m.StopActivation(context.Background(), id, connected.Generation, original.ActivationID); CodeOf(err) != FailureConflict {
				t.Fatalf("old activation Stop: %v", err)
			}
			before, _ := m.Snapshot(context.Background(), id)
			retry() // Already-fired callbacks are harmless after the manual switch.
			after, _ := m.Snapshot(context.Background(), id)
			if before.Sequence != after.Sequence || before.Generation != after.Generation {
				t.Fatal("invalidated timer changed the switch")
			}
			if stopDuringCleanup {
				if _, err := m.Stop(context.Background(), id, connected.Generation); err != nil {
					t.Fatal(err)
				}
				close(cleanupRelease)
				awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.CleanupComplete })
				return
			}
			close(cleanupRelease)
			replacement := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected && s.Generation > connected.Generation })
			if replacement.ActivationID != switched.ActivationID {
				t.Fatal("replacement lost activation")
			}
			if _, err := m.Stop(context.Background(), id, original.Generation); CodeOf(err) != FailureStaleGeneration {
				t.Fatalf("old retry Stop after connect: %v", err)
			}
			if _, err := m.Stop(context.Background(), id, connected.Generation); err != nil {
				t.Fatal(err)
			}
			awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.CleanupComplete })
		})
	}
}

func TestActivationStopFollowsCandidateAndHealthRecovery(t *testing.T) {
	entered := make(chan SessionRef, 3)
	calls := 0
	runtime := lifecycleRuntime(func(ctx context.Context, ref SessionRef, _ RuntimeProfile) (RuntimeLease, error) {
		calls++
		entered <- ref
		if calls == 1 {
			return nil, errors.New("first candidate unavailable")
		}
		return noopRuntimeLease{}, nil
	})
	m, _, id := newRetryManager(t, runtime)
	quietPublicIP(m)
	snap, _ := m.Snapshot(context.Background(), id)
	if _, err := m.Configure(context.Background(), id, snap.Sequence, []byte(retryTestConfig+retryTestConfig)); err != nil {
		t.Fatal(err)
	}
	started := startForRetry(t, m, id, StartTarget{Mode: AutoSelect})
	receiveLifecycle(t, entered)
	receiveLifecycle(t, entered)
	connected := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	if connected.Generation == started.Generation || connected.ActivationID != started.ActivationID {
		t.Fatal("candidate did not preserve activation")
	}
	m.reportHealthFailure(m.session, connected.Generation, errors.New("physical path lost"))
	receiveLifecycle(t, entered)
	recovered := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected && s.Generation > connected.Generation })
	if recovered.ActivationID != started.ActivationID {
		t.Fatal("health recovery changed activation")
	}
	stopped, err := m.StopActivation(context.Background(), id, started.Generation, started.ActivationID)
	if err != nil || stopped.Generation != recovered.Generation {
		t.Fatalf("activation cleanup = %+v, %v", stopped, err)
	}
	awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.CleanupComplete })
}

func TestRetiredPublicIPLookupCannotPublish(t *testing.T) {
	for _, lookupErr := range []error{nil, errors.New("lookup unavailable")} {
		t.Run(map[bool]string{true: "failure", false: "success"}[lookupErr != nil], func(t *testing.T) {
			m := NewManager(ManagerOptions{})
			timers := &manualTimers{}
			m.afterFunc = timers.after
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := m.session
			rec := &PublicIP{After: PublicIPMeasurement{State: PublicIPMeasuring}}
			s.state, s.generation, s.vpnActive = StateConnected, 1, true
			s.attemptCtx, s.cancel, s.publicIP = ctx, cancel, rec
			s.ledger, s.networkLedger, s.cleanupBudget = &ledger{}, &ledger{}, &cleanupBudget{}
			s.cleanupDone, s.recoveryCount = false, autoRecoveryLimit
			entered, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			m.lookupPublicIP = func(context.Context, *http.Client, []string) (string, error) {
				close(entered)
				<-release
				return "192.0.2.2", lookupErr
			}
			go func() { m.measurePublicIPAfter(ctx, s, rec, 1, "127.0.0.1:1"); close(completed) }()
			receiveLifecycle(t, entered)
			m.reportHealthFailure(s, 1, errors.New("health recovery exhausted"))
			m.finish(s, 1, nil)
			retired := awaitLifecycle(t, m, failedWithRetry)
			close(release)
			receiveLifecycle(t, completed)
			after, _ := m.Snapshot(context.Background(), s.id)
			if after.PublicIP == nil || after.PublicIP.After != (PublicIPMeasurement{}) || after.Sequence != retired.Sequence {
				t.Fatalf("late lookup repopulated retired attempt: %+v", after)
			}
			m.startPublicIPAfter(ctx, s, noopRuntimeLease{})
			again, _ := m.Snapshot(context.Background(), s.id)
			if again.Sequence != after.Sequence {
				t.Fatal("retired attempt published measuring")
			}
			stopLifecycle(t, m, 0)
		})
	}
}

func TestRestorePendingTransitionsNotifyObservers(t *testing.T) {
	m := NewManager(ManagerOptions{})
	s := m.session
	before, _ := m.Snapshot(context.Background(), "")
	changed := s.changed
	restore := m.PrepareRestoreAtServiceStart()
	receiveLifecycle(t, changed)
	pending, _ := m.Snapshot(context.Background(), "")
	if !pending.ServiceRestorePending || pending.Sequence <= before.Sequence {
		t.Fatal("pending flag did not advance revision")
	}
	s.mu.Lock()
	changed = s.changed
	s.mu.Unlock()
	if err := restore(context.Background()); CodeOf(err) != FailureNotConfigured {
		t.Fatalf("empty restore = %v", err)
	}
	receiveLifecycle(t, changed)
	after, _ := m.Snapshot(context.Background(), "")
	if after.ServiceRestorePending || after.Sequence <= pending.Sequence {
		t.Fatal("completion did not advance revision")
	}
}
