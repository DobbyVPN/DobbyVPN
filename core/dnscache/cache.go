// Package dnscache keeps endpoint resolution separate from VPN application DNS.
package dnscache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"core/log"
)

const Category = "DNSCache"
const ServerResolveTimeout = 5 * time.Second

// resolverLogIdentity keeps raw network fences out of diagnostics. Formatting
// lazily avoids hashing identities when debug logging is disabled.
type resolverLogIdentity string

func (identity resolverLogIdentity) String() string {
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:8])
}

// StaleAnswerLimit bounds how old a remembered server answer may be when it is
// served because the physical network's DNS failed. It is the lower end of the
// 1 to 3 days RFC 8767 suggests. Any network change drops remembered answers
// anyway, so the limit only matters on one network whose DNS stays broken. A
// server address the admin changed meanwhile fails to connect as it would
// without the answer. staleAnswerEntries bounds how many server names are
// remembered (a profile has only a few).
const (
	StaleAnswerLimit   = 24 * time.Hour
	staleAnswerEntries = 64
)

// staleAnswerWait is the client response timer of RFC 8767: with a remembered
// answer at hand, a caller waits this long for the resolver before using it,
// plus at most staleRecaptureWait to confirm the network.
// A resolver that hangs would otherwise hold every new connection for the
// whole ServerResolveTimeout.
var staleAnswerWait = 1500 * time.Millisecond

// staleTimer starts the client response timer; a test seam.
var staleTimer = func() (<-chan time.Time, func() bool) {
	timer := time.NewTimer(staleAnswerWait)
	return timer.C, timer.Stop
}

// staleRecaptureWait bounds the network capture that must confirm the network
// before a remembered answer is served; the platform may change its network
// without telling the cache (Android advances its own revision).
var staleRecaptureWait = 250 * time.Millisecond

var errNetworkChanged = errors.New("underlying network changed during resolution")

// now is a test seam for answer ages.
var now = time.Now

// Resolver is scoped to the physical network. Its native resolver or captured
// DNS servers own caching and DNS64 answers; Dobby must not pin another CDN TTL.
// The only exception is serve-stale for the VPN server endpoint
// (ResolveServerAddresses, RFC 8767): when a query fails with an error or
// timeout, or has not answered within staleAnswerWait, the last successful
// answer for the server name from the same
// resolver revision may be used, at most StaleAnswerLimit old. The query then
// finishes in the background and its answer replaces the remembered one. Any
// resolver or network change starts a new revision, so an answer is never
// used on another network. With working DNS every lookup still goes to the
// resolver.
type Resolver func(context.Context, string) ([]net.IPAddr, error)

// ResolverSource captures a current physical network before each lookup. The
// returned resolver must reject a result if that native network changes.
type ResolverSource func(context.Context) (string, Resolver, error)

// Cache retains resolver ownership, not a second DNS TTL policy. A revision
// prevents a late lookup on a replaced physical network from being used.
type Cache struct {
	mu       sync.RWMutex
	resolver Resolver
	identity string
	revision uint64
	changed  chan struct{} // closed when revision changes
	source   ResolverSource
	// staticHosts checks local static host mappings for server endpoints.
	// Nil disables the static stage and preserves DNS plus stale fallback.
	staticHosts Resolver
	// lastGood holds the last successful answer per host, used only when a
	// later query in the same revision fails or is slow.
	lastGood map[string]staleAnswer
	// refreshing holds the running background query per host of the newest
	// revision that started one; it stays until it returns, even if cancelled.
	refreshing map[string]*refresh
	// capturing is the one running resolver source capture.
	capturing *capture
	// running counts background queries and captures; Wait waits for them.
	running sync.WaitGroup
	idle    chan struct{} // closed once running reaches zero after Close
	idleSet sync.Once
	// life bounds background queries to the network session that owns the
	// cache; Close ends it.
	life context.Context
	end  context.CancelFunc
}

// capture is one resolver source capture shared by concurrent callers. Its
// fields are written before done is closed.
type capture struct {
	revision uint64
	done     chan struct{}
	identity string
	resolver Resolver
	err      error
	expired  bool // the starter's deadline ended it
}

// refresh is one query that may outlive its caller. Its fields are written
// before done is closed.
type refresh struct {
	revision      uint64
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	staticDone    chan struct{}
	staticMiss    bool
	staticFailure bool
	staticHit     bool
	addresses     []net.IPAddr
	err           error
	failed        bool
}

type staleAnswer struct {
	addresses []net.IPAddr
	revision  uint64
	at        time.Time
	warned    bool // the current failure episode is already logged
}

// NetworkChanged starts a new revision after the platform reports a network
// change. Resolver identities may not tell two networks apart (same interface,
// DHCP address and DNS server), so remembered answers are dropped and an
// in-flight lookup from before the change is rejected.
func (c *Cache) NetworkChanged() {
	c.mu.Lock()
	c.newRevisionLocked()
	if c.source != nil {
		c.resolver = nil
	}
	c.lastGood = nil
	c.cancelRefreshesLocked()
	c.mu.Unlock()
}

// cancelRefreshesLocked stops background queries of an old revision; their
// answers could not be remembered anyway. Each stays registered until it
// returns, so a resolver that ignores cancellation never runs twice for a host
// on one network.
func (c *Cache) cancelRefreshesLocked() {
	for _, r := range c.refreshing {
		r.cancel()
	}
}

// newRevisionLocked starts a new revision and wakes callers waiting in the old.
func (c *Cache) newRevisionLocked() {
	c.revision++
	close(c.changed)
	c.changed = make(chan struct{})
}

// revisionChanged returns a channel closed once revision is no longer current.
func (c *Cache) revisionChanged(revision uint64) <-chan struct{} {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.revision != revision {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return c.changed
}

func New() *Cache {
	life, end := context.WithCancel(context.Background())
	cache := &Cache{revision: 1, changed: make(chan struct{}), life: life, end: end}
	if platformStaticHostsEnabled {
		cache.staticHosts = platformStaticHostLookup
	}
	return cache
}

// Close cancels background queries when the network session that owns the
// cache stops; no new background query or capture starts after it.
func (c *Cache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end()
	c.cancelRefreshesLocked()
}

// Wait returns once the background server queries and captures have
// returned, or when ctx ends. Call it after Close, which stops new ones: the
// network session's protection must outlive this DNS work. Repeated calls
// share one signal.
func (c *Cache) Wait(ctx context.Context) error {
	c.idleSet.Do(func() {
		c.idle = make(chan struct{})
		go func() {
			c.running.Wait()
			close(c.idle)
		}()
	})
	select {
	case <-c.idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("DNS lookups still running: %w", ctx.Err())
	}
}

// captureSource reads the physical network through one capture shared by
// concurrent callers; a caller leaves when its context ends. A platform
// capture may not notice cancellation, so it runs bounded by the cache's life
// and the starting caller's deadline; a caller with time left after that
// deadline ended the capture reads the network again.
func (c *Cache) captureSource(ctx context.Context, source ResolverSource, revision uint64) (string, Resolver, error) {
	for {
		c.mu.Lock()
		k := c.capturing
		if k == nil {
			if err := c.life.Err(); err != nil {
				c.mu.Unlock()
				return "", nil, err
			}
			k = &capture{revision: revision, done: make(chan struct{})}
			c.capturing = k
			c.running.Add(1)
			deadline, ok := ctx.Deadline()
			if !ok {
				deadline = time.Now().Add(ServerResolveTimeout)
			}
			go func() {
				defer c.running.Done()
				captureCtx, cancel := context.WithDeadline(c.life, deadline)
				k.identity, k.resolver, k.err = source(captureCtx)
				k.expired = errors.Is(captureCtx.Err(), context.DeadlineExceeded)
				cancel()
				c.mu.Lock()
				c.capturing = nil
				c.mu.Unlock()
				close(k.done)
			}()
		}
		c.mu.Unlock()
		select {
		case <-k.done:
			if k.revision == revision && (k.err == nil || !k.expired) {
				return k.identity, k.resolver, k.err
			}
			// A capture of an older revision, or one that another caller's
			// deadline ended: read the network again.
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-c.life.Done():
			// The session stopped; the capture stays registered until it returns.
			return "", nil, c.life.Err()
		}
	}
}

func (c *Cache) SetResolverSource(source ResolverSource) {
	c.mu.Lock()
	c.source = source
	c.resolver = nil
	c.newRevisionLocked()
	c.cancelRefreshesLocked()
	c.mu.Unlock()
}

func (c *Cache) SetResolver(identity string, resolver Resolver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setResolverLocked(identity, resolver)
}

func (c *Cache) setResolverLocked(identity string, resolver Resolver) {
	if c.identity == identity && c.resolver != nil {
		return
	}
	c.identity, c.resolver = identity, resolver
	c.newRevisionLocked()
	c.cancelRefreshesLocked()
	log.Infof(Category, "underlying resolver changed identity_hash=%s revision=%d", resolverLogIdentity(identity), c.revision)
}

// ResolveAddresses resolves any name through the physical network: a
// subscription address, an Xray direct destination, an ExcludeIPs host name.
// It never serves or stores a remembered answer: on a DNS failure it fails,
// as before serve-stale.
func (c *Cache) ResolveAddresses(ctx context.Context, host string) ([]net.IPAddr, error) {
	return c.resolve(ctx, host, false)
}

// ResolveServerAddresses resolves the VPN server endpoint of the current
// profile. Only this call remembers answers, and when the physical network's
// DNS fails or hangs it may serve the remembered answer (RFC 8767). Callers
// use it only where the name is known to be the server endpoint.
func (c *Cache) ResolveServerAddresses(ctx context.Context, host string) ([]net.IPAddr, error) {
	return c.resolve(ctx, host, true)
}

func (c *Cache) resolve(ctx context.Context, host string, server bool) ([]net.IPAddr, error) {
	if c == nil {
		return nil, errors.New("underlying resolver is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	started := time.Now()
	host = NormalizeHost(host)
	if host == "" {
		return nil, errors.New("empty host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		addresses := []net.IPAddr{{IP: net.IP(ip.AsSlice()), Zone: ip.Zone()}}
		if server {
			c.mu.RLock()
			identity, revision := c.identity, c.revision
			c.mu.RUnlock()
			logEndpointResolution(ctx, started, host, "literal", "not_applicable", addresses, revision, identity, nil)
		}
		return addresses, nil
	}
	ctx, cancel := context.WithTimeout(ctx, ServerResolveTimeout)
	defer cancel()
	c.mu.RLock()
	source, revision := c.source, c.revision
	c.mu.RUnlock()
	addresses, err := c.resolveOnNetwork(ctx, source, revision, host, server)
	if !server || source == nil || !errors.Is(err, errNetworkChanged) || ctx.Err() != nil || c.life.Err() != nil {
		return addresses, err
	}
	// The platform invalidated a lookup while its dial was still live. Capture
	// the current physical network once, within the original lookup deadline.
	c.mu.RLock()
	source, revision = c.source, c.revision
	c.mu.RUnlock()
	if source == nil {
		return nil, err
	}
	stop := context.AfterFunc(c.life, cancel)
	defer stop()
	addresses, err = c.resolveOnNetwork(ctx, source, revision, host, server)
	log.Infof(Category, "endpoint lookup after network change host=%s addresses=%d err=%v", host, len(addresses), err)
	return addresses, err
}

func (c *Cache) resolveOnNetwork(ctx context.Context, source ResolverSource, revision uint64, host string, server bool) ([]net.IPAddr, error) {
	var identity string
	var resolve Resolver
	if source != nil {
		read := source
		if server {
			// Server lookups share one capture; other names capture on
			// their own, as before.
			read = func(ctx context.Context) (string, Resolver, error) {
				return c.captureSource(ctx, source, revision)
			}
		}
		captured, resolver, err := read(ctx)
		if err != nil {
			return nil, fmt.Errorf("capture underlying resolver: %w", err)
		}
		resolve, revision = c.acceptCapture(captured, resolver, revision)
		if revision == 0 {
			return nil, fmt.Errorf("resolve endpoint %s: %w", host, errNetworkChanged)
		}
		identity = captured
	} else {
		c.mu.RLock()
		resolve, revision, identity = c.resolver, c.revision, c.identity
		c.mu.RUnlock()
	}
	if resolve == nil {
		return nil, errors.New("underlying network resolver is unavailable")
	}
	if server {
		// Server lookups share one query per host, so a burst of new flows
		// does not start a query each, and a cancelled caller (Stop) does not
		// wait for a resolver that ignores its context.
		return c.resolveWithStaleAnswer(ctx, source, resolve, identity, host, revision)
	}
	addresses, _, err := c.lookup(ctx, resolve, identity, host, revision, server, "not_applicable")
	if err != nil {
		return nil, fmt.Errorf("resolve endpoint %s: %w", host, err)
	}
	return addresses, nil
}

// acceptCapture never reinstalls a resolver captured before invalidation.
// Concurrent captures of the same live link can use its current resolver.
func (c *Cache) acceptCapture(identity string, resolver Resolver, revision uint64) (current Resolver, currentRevision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revision == revision {
		c.setResolverLocked(identity, resolver)
	} else if c.resolver == nil || c.identity != identity {
		return nil, 0
	}
	return c.resolver, c.revision
}

// lookup runs one query. A successful server answer is remembered and a
// negative one (no such host, empty answer) forgets the remembered answer;
// failed reports a query that failed in this revision.
func (c *Cache) lookup(ctx context.Context, resolve Resolver, identity, host string, revision uint64, server bool, staticOverride string) ([]net.IPAddr, bool, error) {
	started := time.Now()
	resolveCtx, sourceMarker := withResolutionSourceMarker(ctx)
	addresses, err := resolve(resolveCtx, host)
	source := resolutionSourceOf(sourceMarker)
	var dnsErr *net.DNSError
	failed := (err != nil && (!errors.As(err, &dnsErr) || !dnsErr.IsNotFound)) || ctx.Err() != nil
	c.mu.RLock()
	current := c.revision
	c.mu.RUnlock()
	if current != revision {
		err = errors.Join(err, errNetworkChanged)
		failed = false
	}
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	if err == nil && len(addresses) == 0 {
		err = errors.New("underlying resolver returned no addresses")
	}
	log.Debugf(Category, "underlying lookup identity_hash=%s revision=%d host=%s addresses=%v elapsed=%s err=%v", resolverLogIdentity(identity), revision, host, addresses, time.Since(started), err)
	if server {
		logged := addresses
		if err != nil {
			logged = nil
		}
		logEndpointResolution(ctx, started, host, source, staticOverride, logged, revision, identity, err)
	}
	if err != nil {
		if !failed && current == revision {
			c.forget(host, revision)
		}
		return nil, failed, err
	}
	if server {
		c.remember(host, revision, addresses)
	}
	return addresses, false, nil
}

// hasStaleAnswer reports a remembered answer that could be served now.
func (c *Cache) hasStaleAnswer(host string, revision uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	answer, ok := c.lastGood[host]
	return ok && answer.revision == revision && c.revision == revision && now().Sub(answer.at) <= StaleAnswerLimit
}

// resolveWithStaleAnswer resolves a server name through a query shared by
// concurrent callers for the host. The query runs in the background, bounded
// by ServerResolveTimeout and the cache's life; a caller keeps its own budget
// and leaves when its context ends, the network changes or the cache closes.
// With a remembered answer at hand the caller waits at most staleAnswerWait
// before using it, and a later answer replaces the remembered one.
func (c *Cache) resolveWithStaleAnswer(parent context.Context, source ResolverSource, resolve Resolver, identity, host string, revision uint64) ([]net.IPAddr, error) {
	wait := &staleWait{}
	var stop func() bool
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	timerStarted := false
	for {
		r, err := c.startRefresh(parent, source, resolve, identity, host, revision)
		if err != nil {
			return nil, fmt.Errorf("resolve endpoint %s: %w", host, err)
		}
		if finished, err := c.awaitStatic(parent, r, host, revision); finished {
			return nil, err
		}
		if err := parent.Err(); err != nil {
			return nil, fmt.Errorf("resolve endpoint %s: %w", host, err)
		}
		if err := c.endedFor(revision); err != nil {
			return nil, fmt.Errorf("resolve endpoint %s: %w", host, err)
		}
		if !timerStarted && r.staticMiss {
			timer, stopTimer := staleTimer()
			stop = stopTimer
			wait.timer = timer
			wait.end = time.Now().Add(staleAnswerWait)
			timerStarted = true
		}
		if addresses, finished, err := c.awaitRefresh(parent, source, r, host, revision, wait); finished {
			return addresses, err
		}
		if addresses, retry, err := c.refreshResult(parent, source, r, host, revision, wait.end); !retry {
			if checkErr := c.checkStaticResult(parent, r, host, revision); checkErr != nil {
				return nil, checkErr
			}
			return addresses, err
		}
	}
}

// awaitStatic waits for a shared refresh's local static-host decision before
// any stale DNS answer is considered.
func (c *Cache) awaitStatic(parent context.Context, r *refresh, host string, revision uint64) (bool, error) {
	changed := c.revisionChanged(revision)
	for {
		select {
		case <-r.staticDone:
			return false, nil
		case <-r.done:
			return false, nil
		case <-changed:
			return true, fmt.Errorf("resolve endpoint %s: %w", host, errors.Join(r.ctx.Err(), errNetworkChanged))
		case <-c.life.Done():
			return true, fmt.Errorf("resolve endpoint %s: %w", host, errors.Join(r.ctx.Err(), c.life.Err()))
		case <-parent.Done():
			return true, fmt.Errorf("resolve endpoint %s: %w", host, parent.Err())
		}
	}
}

func (c *Cache) checkStaticResult(parent context.Context, r *refresh, host string, revision uint64) error {
	if !r.staticHit {
		return nil
	}
	if err := parent.Err(); err != nil {
		return fmt.Errorf("resolve endpoint %s: %w", host, err)
	}
	if err := c.endedFor(revision); err != nil {
		return fmt.Errorf("resolve endpoint %s: %w", host, err)
	}
	return nil
}

// staleWait is a caller's client response timer and the end of its wait.
type staleWait struct {
	timer <-chan time.Time
	end   time.Time
}

// awaitRefresh waits until the query r returns, or finishes the caller early:
// with the remembered answer when the timer fires, or with an error when the
// caller's context ends, the network changes or the cache closes, also after
// the query's own deadline, which does not end the caller.
func (c *Cache) awaitRefresh(parent context.Context, source ResolverSource, r *refresh, host string, revision uint64, wait *staleWait) ([]net.IPAddr, bool, error) {
	changed := c.revisionChanged(revision)
	for {
		select {
		case <-r.done:
			return nil, false, nil
		case <-wait.timer:
			wait.timer = nil
			slow := fmt.Errorf("underlying DNS has not answered within %s", staleAnswerWait)
			if parent.Err() == nil && c.life.Err() == nil && c.hasStaleAnswer(host, revision) {
				// The network may have changed while waiting; confirm it.
				current := c.confirmNetwork(parent, source, revision, wait.end)
				if stale, ok := c.staleAnswer(parent, host, current, slow); ok {
					return stale, true, nil
				}
			}
			// The network changed: only the query's own result may be used.
		case <-changed:
			return nil, true, fmt.Errorf("resolve endpoint %s: %w", host, errors.Join(r.ctx.Err(), errNetworkChanged))
		case <-c.life.Done():
			return nil, true, fmt.Errorf("resolve endpoint %s: %w", host, errors.Join(r.ctx.Err(), c.life.Err()))
		case <-parent.Done():
			return nil, true, fmt.Errorf("resolve endpoint %s: %w", host, parent.Err())
		}
	}
}

// refreshResult turns a returned query into the caller's answer, or asks for
// another query when this one ran out of time and the caller has not.
func (c *Cache) refreshResult(parent context.Context, source ResolverSource, r *refresh, host string, revision uint64, waitEnd time.Time) ([]net.IPAddr, bool, error) {
	if r.err == nil {
		if addresses, ok := c.ofRevision(r.addresses, revision); ok {
			return addresses, false, nil
		}
		return nil, false, fmt.Errorf("resolve endpoint %s: %w", host, errNetworkChanged)
	}
	if r.failed && c.life.Err() == nil && c.hasStaleAnswer(host, revision) {
		// The failure may come from a replaced network; read it again.
		current := c.confirmNetwork(parent, source, revision, waitEnd)
		if parent.Err() == nil {
			if stale, ok := c.staleAnswer(parent, host, current, r.err); ok {
				return stale, false, nil
			}
		}
	}
	if !r.staticFailure && errors.Is(r.ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil && c.endedFor(revision) == nil {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("resolve endpoint %s: %w", host, r.err)
}

// endedFor reports why a caller of revision must stop waiting, if it must.
func (c *Cache) endedFor(revision uint64) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.life.Err(); err != nil {
		return err
	}
	if c.revision != revision {
		return errNetworkChanged
	}
	return nil
}

// startRefresh joins the running background query for host in revision or
// starts one. At most one query per host and network revision runs, even when
// a resolver ignores cancellation, and none starts after Close. A query of an
// older network is cancelled but may still run; it does not hold the new
// network's lookups, and Wait waits for it too.
func (c *Cache) startRefresh(parent context.Context, source ResolverSource, resolve Resolver, identity, host string, revision uint64) (*refresh, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.refreshing[host]; r != nil && r.revision == revision {
		return r, nil
	}
	if c.revision != revision {
		return nil, errNetworkChanged
	}
	if err := c.life.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c.life, ServerResolveTimeout)
	ctx = InheritEndpointIdentity(ctx, parent)
	r := &refresh{revision: revision, ctx: ctx, cancel: cancel, done: make(chan struct{}), staticDone: make(chan struct{})}
	if c.refreshing == nil {
		c.refreshing = make(map[string]*refresh)
	}
	c.refreshing[host] = r
	c.running.Add(1)
	go func() {
		defer c.running.Done()
		defer cancel()
		c.runRefresh(ctx, source, resolve, identity, host, revision, r)
		c.mu.Lock()
		if c.refreshing[host] == r {
			delete(c.refreshing, host)
		}
		c.mu.Unlock()
		close(r.done)
	}()
	return r, nil
}

// runRefresh performs the static-host stage and, on a miss, the shared
// physical-network lookup. staticDone is closed after the static decision.
func (c *Cache) runRefresh(ctx context.Context, source ResolverSource, resolve Resolver, identity, host string, revision uint64, r *refresh) {
	staticClosed := false
	closeStatic := func(miss bool) {
		if staticClosed {
			return
		}
		r.staticMiss = miss
		staticClosed = true
		close(r.staticDone)
	}
	defer closeStatic(false)

	if c.staticHosts != nil {
		c.runStaticRefresh(ctx, source, resolve, identity, host, revision, r, closeStatic)
		return
	}
	closeStatic(true)
	r.addresses, r.failed, r.err = c.lookup(ctx, resolve, identity, host, revision, true, "not_applicable")
}

// runStaticRefresh resolves a server endpoint from static hosts before the
// captured physical DNS lookup. Static answers never enter the stale store.
func (c *Cache) runStaticRefresh(ctx context.Context, source ResolverSource, resolve Resolver, identity, host string, revision uint64, r *refresh, closeStatic func(bool)) {
	staticHosts := c.staticHosts
	started := time.Now()
	addresses, staticErr := staticHosts(ctx, host)
	if staticErr != nil {
		if err := c.endedFor(revision); err != nil {
			staticErr = errors.Join(staticErr, err)
		}
		if err := ctx.Err(); err != nil {
			staticErr = errors.Join(staticErr, err)
		}
		if err := c.life.Err(); err != nil {
			staticErr = errors.Join(staticErr, err)
		}
		closeStatic(false)
		r.err = staticErr
		r.failed = false
		r.staticFailure = true
		logEndpointResolution(ctx, started, host, "static_hosts", "error", nil, revision, identity, staticErr)
		return
	}
	if len(addresses) == 0 {
		closeStatic(true)
		r.addresses, r.failed, r.err = c.lookup(ctx, resolve, identity, host, revision, true, "miss")
		return
	}
	if fenceErr := c.currentNetwork(ctx, source, revision); fenceErr != nil {
		closeStatic(false)
		r.err = fenceErr
		r.failed = false
		logEndpointResolution(ctx, started, host, "static_hosts", "hit", nil, revision, identity, fenceErr)
		return
	}
	accepted, ok := c.ofRevision(addresses, revision)
	if !ok {
		err := errors.Join(errNetworkChanged, ctx.Err(), c.life.Err())
		closeStatic(false)
		r.err = err
		r.failed = false
		logEndpointResolution(ctx, started, host, "static_hosts", "hit", nil, revision, identity, err)
		return
	}
	closeStatic(false)
	r.addresses = accepted
	r.failed = false
	r.err = nil
	r.staticHit = true
	logEndpointResolution(ctx, started, host, "static_hosts", "hit", accepted, revision, identity, nil)
}

// currentNetwork rechecks the live physical network before accepting a static
// host answer. A replaced or unavailable network rejects the answer.
func (c *Cache) currentNetwork(ctx context.Context, source ResolverSource, revision uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.endedFor(revision); err != nil {
		return err
	}
	if source != nil {
		if current := c.recapture(ctx, source, revision); current != revision {
			return errors.Join(errNetworkChanged, ctx.Err(), c.life.Err())
		}
	}
	if err := c.endedFor(revision); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// ofRevision copies a background answer if its revision is still current.
func (c *Cache) ofRevision(addresses []net.IPAddr, revision uint64) ([]net.IPAddr, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.revision != revision {
		return nil, false
	}
	return cloneAddresses(addresses), true
}

// cloneAddresses copies the address structs and their IP bytes, so callers and
// the remembered answers never share memory.
func cloneAddresses(addresses []net.IPAddr) []net.IPAddr {
	clone := make([]net.IPAddr, len(addresses))
	for i, address := range addresses {
		clone[i] = net.IPAddr{IP: append(net.IP(nil), address.IP...), Zone: address.Zone}
	}
	return clone
}

// forget drops the remembered answer after a negative answer in revision.
func (c *Cache) forget(host string, revision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if answer, ok := c.lastGood[host]; ok && answer.revision == revision && c.revision == revision {
		delete(c.lastGood, host)
	}
}

// remember stores a successful answer unless the revision changed meanwhile.
// When the store is full, the oldest answer gives way.
func (c *Cache) remember(host string, revision uint64, addresses []net.IPAddr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revision != revision {
		return
	}
	if c.lastGood == nil {
		c.lastGood = make(map[string]staleAnswer)
	}
	if _, known := c.lastGood[host]; !known && len(c.lastGood) >= staleAnswerEntries {
		oldest := ""
		for name, answer := range c.lastGood {
			if oldest == "" || answer.at.Before(c.lastGood[oldest].at) {
				oldest = name
			}
		}
		delete(c.lastGood, oldest)
	}
	c.lastGood[host] = staleAnswer{addresses: cloneAddresses(addresses), revision: revision, at: now()}
}

// confirmNetwork reads the network again within what is left of the wait, but
// never with less than staleRecaptureWait, and returns the revision to check.
func (c *Cache) confirmNetwork(parent context.Context, source ResolverSource, revision uint64, waitEnd time.Time) uint64 {
	deadline := time.Now().Add(staleRecaptureWait)
	if waitEnd.After(deadline) {
		deadline = waitEnd
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	return c.recapture(ctx, source, revision)
}

// recapture reads the physical network again after a failed query: a native
// resolver may fail because the network was replaced before the cache's
// revision changed. A new identity starts a new revision, so the answer from
// the old network is not used. It returns the revision to check.
func (c *Cache) recapture(ctx context.Context, source ResolverSource, revision uint64) uint64 {
	if source == nil {
		return revision
	}
	identity, resolver, err := c.captureSource(ctx, source, revision)
	if err != nil {
		return 0 // no current network: nothing may be served
	}
	if _, current := c.acceptCapture(identity, resolver, revision); current != revision {
		return 0
	}
	return revision
}

// staleAnswer returns the last answer for host if it belongs to the current
// revision and is recent enough. The revision is checked under the same lock
// as the decision. The first use in a failure episode is logged once; a
// successful lookup ends it.
func (c *Cache) staleAnswer(ctx context.Context, host string, revision uint64, cause error) ([]net.IPAddr, bool) {
	started := time.Now()
	c.mu.Lock()
	answer, ok := c.lastGood[host]
	age := now().Sub(answer.at)
	if !ok || revision == 0 || answer.revision != revision || c.revision != revision || age > StaleAnswerLimit {
		c.mu.Unlock()
		return nil, false
	}
	if !answer.warned {
		answer.warned = true
		c.lastGood[host] = answer
		log.Warn(Category, "underlying DNS failed; using the last known endpoint address", map[string]any{
			"host": host, "answer_age_ms": age.Milliseconds(), "cause": cause.Error(),
		})
	}
	identity := c.identity
	hasStaticHosts := c.staticHosts != nil
	staticOverride := "not_applicable"
	if hasStaticHosts {
		staticOverride = "miss"
	}
	addresses := cloneAddresses(answer.addresses)
	c.mu.Unlock()
	logEndpointResolution(ctx, started, host, "stale_dns", staticOverride, addresses, revision, identity, nil)
	return addresses, true
}

func NormalizeHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}
