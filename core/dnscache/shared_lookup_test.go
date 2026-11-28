package dnscache_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/dnscache"
)

// Many flows that need the server's address at once, with no remembered
// answer, start one query; when they are cancelled they return at once even
// though the resolver does not notice its context.
func TestServerLookupsShareOneQueryAndLeaveOnCancel(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var queries atomic.Int32
	cache := dnscache.New()
	t.Cleanup(cache.Close)
	cache.SetResolver("home-wifi", func(context.Context, string) ([]net.IPAddr, error) {
		queries.Add(1)
		<-release // ignores its context, like a blocked system call
		return nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithCancel(context.Background())
	const callers = 50
	var done sync.WaitGroup
	for range callers {
		done.Add(1)
		go func() {
			defer done.Done()
			_, _ = cache.ResolveServerAddresses(ctx, "outline.example")
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for queries.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let every caller join
	if got := queries.Load(); got != 1 {
		t.Fatalf("%d concurrent server lookups started %d queries, want 1", callers, got)
	}
	cancel()
	returned := make(chan struct{})
	go func() { done.Wait(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("cancelled callers are still waiting for a resolver that ignores its context")
	}
}
