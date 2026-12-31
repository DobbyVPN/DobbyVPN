package runtime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"core/sessionapi"
)

type testHealthSignal struct {
	wake   chan struct{}
	failed bool
}

func (s *testHealthSignal) TransportErrors() <-chan struct{} { return s.wake }
func (s *testHealthSignal) TransportFailed() bool            { return s.failed }

func TestTransportHealthConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		nativeRecovery, probeRecovery, wantCalls int
	}{
		{"persistent failure", 0, 0, 4},
		{"native recovered during check", 2, 0, 2},
		{"health probe recovered", 0, 3, 3},
		{"stale notification", 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &testHealthSignal{wake: make(chan struct{}, 1)}
				l := &lease{transport: source}
				failure := errors.New("unreachable")
				calls := 0
				check := func(context.Context, sessionapi.SessionRef, string) error {
					calls++
					if calls == tc.nativeRecovery {
						source.failed = false
					}
					if calls == 1 || calls == tc.probeRecovery {
						return nil
					}
					return failure
				}
				l.startHealthMonitor(t.Context(), sessionapi.SessionRef{Generation: 3}, "", check, connectedHealthInterval, connectedHealthFailureThreshold)
				synctest.Wait()
				source.failed = tc.nativeRecovery != 1
				source.wake <- struct{}{}
				synctest.Wait()
				if err := l.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
				if calls != tc.wantCalls {
					t.Fatalf("checks before next timer: got %d want %d", calls, tc.wantCalls)
				}
				if err := <-l.HealthFailures(); errors.Is(err, failure) != (tc.wantCalls == 4) {
					t.Fatalf("unexpected recovery result: %v", err)
				}
			})
		})
	}
}

func TestTransportHealthStopWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &testHealthSignal{wake: make(chan struct{}, 1), failed: true}
		l := &lease{transport: source}
		calls := 0
		l.startHealthMonitor(t.Context(), sessionapi.SessionRef{}, "", func(ctx context.Context, _ sessionapi.SessionRef, _ string) error {
			calls++
			if calls == 1 {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}, time.Hour, 3)
		synctest.Wait()
		source.wake <- struct{}{}
		synctest.Wait()
		if err := l.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || <-l.HealthFailures() != nil {
			t.Fatal("stop triggered another check or recovery")
		}
	})
}
