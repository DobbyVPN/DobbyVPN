package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lifecycleStore struct {
	mu                 sync.Mutex
	source, activation []byte
}

func (s *lifecycleStore) Load(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.source...), nil
}
func (s *lifecycleStore) Save(_ context.Context, b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = append([]byte(nil), b...)
	return nil
}
func (s *lifecycleStore) Clear(ctx context.Context) error { return s.Save(ctx, nil) }
func (s *lifecycleStore) LoadActivation(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.activation...), nil
}
func (s *lifecycleStore) SaveActivation(_ context.Context, b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activation = append([]byte(nil), b...)
	return nil
}

type lifecycleLoader func(context.Context, []byte) (LoadedConfig, error)

func (f lifecycleLoader) Load(ctx context.Context, b []byte) (LoadedConfig, error) { return f(ctx, b) }

const restoreTestSource = "https://subscription.invalid/config"

func mobileRestoreManager(t *testing.T, enabled bool, loader ConfigLoader, runtime Runtime) *Manager {
	t.Helper()
	parsed, err := parseConfig([]byte(retryTestConfig))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(savedActivation{Version: 2, Enabled: enabled, Mode: ProfileIndex, Index: 0, Digest: parsed.digest, Source: restoreTestSource})
	if err != nil {
		t.Fatal(err)
	}
	store := &lifecycleStore{source: []byte(restoreTestSource), activation: saved}
	m := NewManager(ManagerOptions{SourceStore: store, Loader: loader, Runtime: runtime})
	m.afterFunc = (&manualTimers{}).after
	quietPublicIP(m)
	return m
}
func restoredConfig() LoadedConfig {
	return LoadedConfig{Raw: []byte(retryTestConfig), Kind: ConfigSourceURL, SourceURL: restoreTestSource}
}

type restoreSleep struct {
	delay time.Duration
	fire  func()
}

func manualRestoreClock() (restoreClock, <-chan restoreSleep) {
	var mu sync.Mutex
	now := retryTestNow
	sleeps := make(chan restoreSleep, 1)
	return restoreClock{now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }, sleep: func(ctx context.Context, delay time.Duration) error {
		release := make(chan struct{})
		sleeps <- restoreSleep{delay: delay, fire: func() { mu.Lock(); now = now.Add(delay); mu.Unlock(); close(release) }}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}, sleeps
}

type restoreOutcome struct {
	result StartResult
	err    error
}

func beginMobileRestore(m *Manager, clock restoreClock) <-chan restoreOutcome {
	done := make(chan restoreOutcome, 1)
	go func() {
		result, err := m.restoreMobile(context.Background(), true, clock)
		done <- restoreOutcome{result, err}
	}()
	return done
}
func TestMobileRestoreRetriesSourceAndPreservesSavedSelection(t *testing.T) {
	var loads atomic.Int32
	loader := lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) {
		if loads.Add(1) == 1 {
			return LoadedConfig{}, errSourceUnreachable
		}
		return restoredConfig(), nil
	})
	m := mobileRestoreManager(t, true, loader, &switchRuntime{})
	clock, sleeps := manualRestoreClock()
	done := beginMobileRestore(m, clock)
	pause := receiveLifecycle(t, sleeps)
	if pause.delay != autoRetryDelays[0] {
		t.Fatalf("first backoff = %s", pause.delay)
	}
	if _, err := m.RestoreMobile(context.Background(), true); CodeOf(err) != FailureConflict {
		t.Fatalf("parallel restore = %v", err)
	}
	pause.fire()
	outcome := receiveLifecycle(t, done)
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	snapshot := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	if loads.Load() != 2 || snapshot.ActiveMode != ProfileIndex || snapshot.ActiveIndex != 0 || snapshot.ActivationID != outcome.result.ActivationID {
		t.Fatalf("restored selection = %+v, loads=%d", snapshot, loads.Load())
	}
	stopLifecycle(t, m, snapshot.ActivationID)
}
func TestStopCancelsMobileRestoreBackoff(t *testing.T) {
	var loads atomic.Int32
	loader := lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) {
		loads.Add(1)
		return LoadedConfig{}, errSourceUnreachable
	})
	runtime := &switchRuntime{}
	m := mobileRestoreManager(t, true, loader, runtime)
	clock, sleeps := manualRestoreClock()
	done := beginMobileRestore(m, clock)
	pause := receiveLifecycle(t, sleeps)
	snapshot, _ := m.Snapshot(context.Background(), "")
	if snapshot.PrimaryAction != primaryActionStop {
		t.Fatal("restore backoff did not expose Stop")
	}
	if _, err := m.Stop(context.Background(), snapshot.SessionID, snapshot.Generation); err != nil {
		t.Fatal(err)
	}
	outcome := receiveLifecycle(t, done)
	if !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("stopped restore = %v", outcome.err)
	}
	pause.fire()
	if loads.Load() != 1 || runtime.startCount() != 0 {
		t.Fatal("restore continued after Stop")
	}
}

type restoreNetworkRuntime struct {
	switchRuntime
	networks atomic.Int32
	fail     FailureCode
}

func (r *restoreNetworkRuntime) PrepareNetwork(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error) {
	if r.networks.Add(1) == 1 {
		return nil, failure(r.fail, "network not ready")
	}
	return noopRuntimeLease{}, nil
}
func TestConnectivityWakesMobileRestoreWithoutDuplicateAcquisition(t *testing.T) {
	runtime := &restoreNetworkRuntime{fail: FailureNetworkUnavailable}
	m := mobileRestoreManager(t, true, lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) { return restoredConfig(), nil }), runtime)
	clock, sleeps := manualRestoreClock()
	done := beginMobileRestore(m, clock)
	receiveLifecycle(t, sleeps)
	snapshot, _ := m.Snapshot(context.Background(), "")
	if err := m.NetworkEventForNetwork(context.Background(), snapshot.SessionID, snapshot.NetworkGeneration, "connectivity"); err != nil {
		t.Fatal(err)
	}
	outcome := receiveLifecycle(t, done)
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	connected := awaitLifecycle(t, m, func(s SnapshotResult) bool { return s.State == StateConnected })
	if runtime.networks.Load() != 2 || runtime.startCount() != 1 {
		t.Fatalf("network attempts=%d starts=%d", runtime.networks.Load(), runtime.startCount())
	}
	stopLifecycle(t, m, connected.ActivationID)
}
func TestMobileRestoreDoesNotRetryDisabledInvalidOrPermissionFailure(t *testing.T) {
	for _, kind := range []string{"disabled", "missing", "malformed", "invalid", "permission"} {
		t.Run(kind, func(t *testing.T) {
			loader := lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) {
				if kind == "invalid" {
					return LoadedConfig{}, failure(FailureMalformedConfig, "invalid configuration")
				}
				return restoredConfig(), nil
			})
			runtime := &restoreNetworkRuntime{fail: FailurePlatform}
			m := mobileRestoreManager(t, kind != "disabled", loader, runtime)
			store := m.sourceStore.(*lifecycleStore)
			if kind == "missing" {
				store.activation = nil
			}
			if kind == "malformed" {
				store.activation = []byte("invalid")
			}
			clock, _ := manualRestoreClock()
			outcome := receiveLifecycle(t, beginMobileRestore(m, clock))
			if kind == "disabled" && (outcome.err != nil || outcome.result.Generation != 0) {
				t.Fatalf("disabled restore=%+v", outcome)
			}
			if kind != "disabled" && outcome.err == nil {
				t.Fatal("invalid restore succeeded")
			}
			if kind == "permission" && runtime.networks.Load() != 1 {
				t.Fatal("permission failure did not reach platform")
			}
			if kind != "permission" && runtime.networks.Load() != 0 {
				t.Fatal("invalid activation acquired network")
			}
			if runtime.startCount() != 0 {
				t.Fatal("failed restore started runtime")
			}
		})
	}
}
func TestMobileRestoreBackoffHasBoundedWindow(t *testing.T) {
	var loads atomic.Int32
	m := mobileRestoreManager(t, true, lifecycleLoader(func(context.Context, []byte) (LoadedConfig, error) {
		loads.Add(1)
		return LoadedConfig{}, errSourceUnreachable
	}), &switchRuntime{})
	var elapsed time.Duration
	clock := restoreClock{now: func() time.Time { return retryTestNow.Add(elapsed) }, sleep: func(_ context.Context, d time.Duration) error { elapsed += d; return nil }}
	if _, err := m.restoreMobile(context.Background(), true, clock); err == nil {
		t.Fatal("unreachable source succeeded")
	}
	if elapsed > restoreRetryWindow || loads.Load() != 5 {
		t.Fatalf("window elapsed=%s attempts=%d", elapsed, loads.Load())
	}
}

func TestStoppedRestoreReportsCancellationToNativeLifecycle(t *testing.T) {
	m := NewManager(ManagerOptions{})
	s := m.session
	s.generation, s.activationID, s.stopRequested = 1, 1, true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForRestoredNetwork(ctx, s, 1, 1); CodeOf(err) != FailureCanceled {
		t.Fatalf("canceled restore = %v", err)
	}
	if err := waitForRestoredNetwork(context.Background(), s, 1, 1); CodeOf(err) != FailureCanceled {
		t.Fatalf("stopped restore = %v", err)
	}
}
