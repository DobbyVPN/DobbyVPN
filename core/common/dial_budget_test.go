package common

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestDialCandidatesReservesFallbackBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		start := time.Now()
		calls := 0
		client, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		got, err := DialCandidates(parent, []int{1, 2}, func(ctx context.Context, candidate int) (net.Conn, error) {
			calls++
			if candidate == 1 {
				<-ctx.Done()
				if time.Since(start) != 2*time.Second {
					t.Errorf("first budget = %s", time.Since(start))
				}
				return nil, ctx.Err()
			}
			if parent.Err() != nil {
				t.Fatal("fallback started after parent expired")
			}
			return client, nil
		})
		if err != nil || got != client || calls != 2 {
			t.Fatalf("got %v, %v, calls %d", got, err, calls)
		}
		time.Sleep(3 * time.Second)
		done := make(chan error, 1)
		go func() { _, err := got.Write([]byte{1}); done <- err }()
		var b [1]byte
		if _, err := peer.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal("setup cancellation closed stream:", err)
		}
	})
}

func TestDialCandidatesCancellationAndFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		calls := 0
		first := errors.New("first")
		_, err := DialCandidates(parent, []int{1, 2}, func(ctx context.Context, _ int) (net.Conn, error) {
			calls++
			cancel()
			<-ctx.Done()
			return nil, first
		})
		if calls != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, first) {
			t.Fatalf("calls %d, err %v", calls, err)
		}
		second := errors.New("second")
		_, err = DialCandidates(context.Background(), []error{first, second}, func(_ context.Context, e error) (net.Conn, error) { return nil, e })
		if !errors.Is(err, first) || !errors.Is(err, second) {
			t.Fatal(err)
		}
		_, err = DialCandidates(context.Background(), []int{}, func(context.Context, int) (net.Conn, error) { t.Fatal("empty candidates dialed"); return nil, nil })
		if err == nil {
			t.Fatal("empty candidates succeeded")
		}
	})
}

func TestDialCandidatesWithoutParentDeadlineIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		_, err := DialCandidates(context.Background(), []int{1, 2}, func(ctx context.Context, _ int) (net.Conn, error) { calls++; <-ctx.Done(); return nil, ctx.Err() })
		if calls != 2 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != SetupTimeout {
			t.Fatalf("calls %d, elapsed %s, err %v", calls, time.Since(start), err)
		}
	})
}

func TestDialCandidatesRejectsLateSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		client, peer := net.Pipe()
		defer peer.Close()
		calls := 0
		conn, err := DialCandidates(parent, []int{1, 2}, func(ctx context.Context, _ int) (net.Conn, error) {
			calls++
			cancel()
			<-ctx.Done()
			return client, nil
		})
		if conn != nil || !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("late success conn=%v err=%v calls=%d", conn, err, calls)
		}
		if _, err := peer.Write([]byte{1}); err == nil {
			t.Fatal("late socket survived cancellation")
		}
	})
}

func TestDialCandidatesRedistributesUnusedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		start := time.Now()
		calls := 0
		_, err := DialCandidates(parent, []int{1, 2}, func(ctx context.Context, candidate int) (net.Conn, error) {
			calls++
			if candidate == 1 {
				return nil, errors.New("no route")
			}
			deadline, _ := ctx.Deadline()
			if deadline.Sub(start) != 4*time.Second {
				t.Fatalf("fallback deadline: %s", deadline.Sub(start))
			}
			return nil, errors.New("refused")
		})
		if calls != 2 || err == nil {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}
