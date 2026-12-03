package sessionapi

import (
	"context"
	"sync/atomic"
	"testing"
)

type lifecycleProber struct{ probes atomic.Int32 }

func (p *lifecycleProber) Stop(context.Context) error { return nil }
func (p *lifecycleProber) ProbeNow(string)            { p.probes.Add(1) }

type eventRuntime struct {
	lifecycleRuntime
	invalidations atomic.Int32
}

func (r *eventRuntime) NetworkChanged() { r.invalidations.Add(1) }
func TestNetworkEventsRejectRetiredNativeOwner(t *testing.T) {
	prober := &lifecycleProber{}
	runtime := &eventRuntime{lifecycleRuntime: func(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error) { return prober, nil }}
	m, _, id := newRetryManager(t, runtime)
	quietPublicIP(m)
	startForRetry(t, m, id, StartTarget{Mode: ProfileIndex})
	first := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	stopLifecycle(t, m, first.ActivationID)
	if err := m.NetworkEventForNetwork(context.Background(), id, first.NetworkGeneration, "wake"); CodeOf(err) != FailureStaleGeneration {
		t.Fatalf("stopped event=%v", err)
	}
	startForRetry(t, m, id, StartTarget{Mode: ProfileIndex})
	second := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	if err := m.NetworkEventForNetwork(context.Background(), id, first.NetworkGeneration, "path"); CodeOf(err) != FailureStaleGeneration {
		t.Fatalf("retired event=%v", err)
	}
	if runtime.invalidations.Load() != 0 || prober.probes.Load() != 0 {
		t.Fatal("retired owner reached recovery")
	}
	if err := m.NetworkEventForNetwork(context.Background(), id, second.NetworkGeneration, "wake"); err != nil {
		t.Fatal(err)
	}
	if runtime.invalidations.Load() != 1 || prober.probes.Load() != 1 {
		t.Fatal("wake did not reach current monitor")
	}
	stopLifecycle(t, m, second.ActivationID)
}
func TestOfflineRefreshSurvivesPathEventDuringPreparation(t *testing.T) {
	entered, release, fetch := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
	runtime := lifecycleRuntime(func(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error) {
		close(entered)
		<-release
		return noopRuntimeLease{}, nil
	})
	m, _, id := newRetryManager(t, runtime)
	quietPublicIP(m)
	m.loader = lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) { fetch <- struct{}{}; return restoredConfig(), nil })
	s := m.session
	s.mu.Lock()
	s.offlineAcceptedAt = retryTestNow.Format("2006-01-02T15:04:05Z07:00")
	s.offlineRefreshPending = true
	s.loaded.sourceURL = restoreTestSource
	s.loaded.sourceKind = ConfigSourceURL
	s.mu.Unlock()
	startForRetry(t, m, id, StartTarget{Mode: ProfileIndex})
	receiveLifecycle(t, entered)
	preparing, _ := m.Snapshot(context.Background(), id)
	if err := m.NetworkEventForNetwork(context.Background(), id, preparing.NetworkGeneration, "path"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fetch:
		t.Fatal("refreshed before CONNECTED")
	default:
	}
	close(release)
	receiveLifecycle(t, fetch)
	connected := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected && s.OfflineAcceptedAt == "" })
	if err := m.NetworkEventForNetwork(context.Background(), id, connected.NetworkGeneration, "wake"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fetch:
		t.Fatal("offline refresh was duplicated")
	default:
	}
	stopLifecycle(t, m, connected.ActivationID)
}
func TestLateOfflineRefreshCannotReplaceStoppedInventory(t *testing.T) {
	m, _, id := newRetryManager(t, &switchRuntime{})
	quietPublicIP(m)
	startForRetry(t, m, id, StartTarget{Mode: ProfileIndex})
	connected := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	s := m.session
	s.mu.Lock()
	s.offlineAcceptedAt = "saved"
	s.loaded.sourceURL = restoreTestSource
	epoch := s.restoreEpoch
	ctx := s.attemptCtx
	s.mu.Unlock()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.loader = lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) {
		close(entered)
		<-release
		return restoredConfig(), nil
	})
	go func() { m.refreshAfterOfflineRestore(ctx, restoreTestSource, epoch, connected.Generation); close(done) }()
	receiveLifecycle(t, entered)
	stopLifecycle(t, m, connected.ActivationID)
	stopped, _ := m.Snapshot(context.Background(), id)
	close(release)
	receiveLifecycle(t, done)
	after, _ := m.Snapshot(context.Background(), id)
	if after.Sequence != stopped.Sequence || after.Digest != stopped.Digest {
		t.Fatal("late refresh replaced stopped state")
	}
}
