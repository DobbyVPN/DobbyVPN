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

// A caller that joins a shared query just before its deadline keeps its own
// budget: when the query runs out of time, the caller starts the next one. A
// resolver that ignores cancellation never runs twice for a host at once.
func TestLateJoinerKeepsItsOwnBudget(t *testing.T) {
	var calls, running, most atomic.Int32
	cache := dnscache.New()
	t.Cleanup(cache.Close)
	cache.SetResolver("home-wifi", func(context.Context, string) ([]net.IPAddr, error) {
		now := running.Add(1)
		defer running.Add(-1)
		if now > most.Load() {
			most.Store(now)
		}
		if calls.Add(1) == 1 {
			time.Sleep(dnscache.ServerResolveTimeout + time.Second) // ignores its context
			return nil, context.DeadlineExceeded
		}
		return []net.IPAddr{{IP: net.ParseIP("192.0.2.7")}}, nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := cache.ResolveServerAddresses(context.Background(), "outline.example")
		first <- err
	}()
	time.Sleep(dnscache.ServerResolveTimeout - 500*time.Millisecond)
	addresses, err := cache.ResolveServerAddresses(context.Background(), "outline.example")
	if err != nil || len(addresses) != 1 || addresses[0].IP.String() != "192.0.2.7" {
		t.Fatalf("late caller got %v, %v; want the next query's answer within its own budget", addresses, err)
	}
	if err := <-first; err == nil {
		t.Fatal("the first caller must run out of its own budget")
	}
	if n := most.Load(); n != 1 {
		t.Fatalf("%d queries ran at once for one host, want 1", n)
	}
}

// A resolver source that does not notice cancellation (reading the Windows
// network) is shared by concurrent callers, cancelled callers leave at once,
// and Wait reports it until it returns.
func TestStuckSourceCaptureIsSharedAndAwaited(t *testing.T) {
	release := make(chan struct{})
	var captures atomic.Int32
	cache := dnscache.New()
	cache.SetResolverSource(func(context.Context) (string, dnscache.Resolver, error) {
		captures.Add(1)
		<-release
		return "", nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithCancel(context.Background())
	const callers = 20
	var done sync.WaitGroup
	for range callers {
		done.Add(1)
		go func() {
			defer done.Done()
			_, _ = cache.ResolveServerAddresses(ctx, "outline.example")
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for captures.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := captures.Load(); n != 1 {
		t.Fatalf("%d concurrent callers started %d captures, want 1", callers, n)
	}
	cancel()
	returned := make(chan struct{})
	go func() { done.Wait(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("cancelled callers are still waiting for a capture that ignores its context")
	}
	cache.Close()
	short, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if err := cache.Wait(short); err == nil {
		t.Fatal("Wait must report a capture that is still running")
	}
	close(release)
	if err := cache.Wait(context.Background()); err != nil {
		t.Fatalf("Wait after the capture returned: %v", err)
	}
}
