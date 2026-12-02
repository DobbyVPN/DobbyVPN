package common

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCleanupJoinsAcrossDeadlinesAndConcurrentCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c Cleanup
		var calls atomic.Int32
		held := make(chan struct{})
		cleanup := func() error { calls.Add(1); <-held; return nil }
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if err := c.CloseContext(ctx, cleanup); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		results := make(chan error, 8)
		for range 8 {
			go func() { results <- c.CloseContext(context.Background(), cleanup) }()
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("cleanup workers = %d", calls.Load())
		}
		close(held)
		for range 8 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if err := c.CloseContext(ctx, cleanup); err != nil {
			t.Fatal("completed cleanup:", err)
		}
		if calls.Load() != 1 {
			t.Fatal("successful cleanup repeated")
		}
	})
}

func TestCleanupRetriesActualFailure(t *testing.T) {
	var c Cleanup
	fail := errors.New("close failed")
	if err := c.CloseContext(context.Background(), func() error { return fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if err := c.CloseContext(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
