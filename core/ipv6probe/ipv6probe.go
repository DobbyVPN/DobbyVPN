// Package ipv6probe finds out whether a VPN profile's server forwards IPv6, so
// the packet stack can refuse IPv6 connections at once when it does not and
// applications fall back to IPv4 instead of waiting (issue #341).
package ipv6probe

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"time"

	"core/log"
)

const Category = "IPv6"

const (
	// ProbeTimeout bounds one end-to-end probe through the profile.
	ProbeTimeout = 4 * time.Second
	// UnsupportedRetry is how long a "no IPv6" result is trusted before the
	// profile is probed again; the last result stays in force meanwhile.
	UnsupportedRetry = time.Minute
	// InconclusiveRetry spaces probes while the profile itself is
	// unreachable, so a stream of IPv6 connects does not keep dialing it.
	InconclusiveRetry = 15 * time.Second
	probeRequest      = "HEAD / HTTP/1.0\r\n\r\n"
)

// A reply from an IPv6 target proves that the server forwards IPv6; a stream
// dial alone does not, because the protocol only connects to the server. The
// targets are several independent public IPv6 endpoints of different operators,
// on ports 80 and 443, so IPv6 counts as missing only when none of them answers
// while the IPv4 control does. When the control is silent too, the profile
// itself is unreachable and the probe says nothing about IPv6.
var (
	Targets = []string{
		"[2606:4700:4700::1111]:80", "[2606:4700:4700::1111]:443",
		"[2001:4860:4860::8888]:80", "[2001:4860:4860::8888]:443",
		"[2620:fe::fe]:80", "[2620:fe::fe]:443",
		"[2620:119:35::35]:80", "[2620:119:35::35]:443",
	}
	IPv4Target = "1.1.1.1:80"
)

// Capability remembers whether the profile's server forwards IPv6. It never
// blocks: an unknown or stale answer starts a background probe, and IPv6 counts
// as available until a conclusive probe shows otherwise.
type Capability struct {
	mu          sync.Mutex
	unsupported bool
	checkedAt   time.Time
	retryAfter  time.Time
	probing     bool
	Now         func() time.Time // a test clock; nil uses time.Now
}

func (c *Capability) clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Unavailable reports whether IPv6 is known not to work through the profile.
// probe returns whether IPv6 works and whether the answer is conclusive; it runs
// through submit so the device waits for it on close.
func (c *Capability) Unavailable(submit func(func()) error, probe func() (supported, conclusive bool)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	stale := c.checkedAt.IsZero() || (c.unsupported && c.clock().Sub(c.checkedAt) >= UnsupportedRetry)
	if stale && !c.probing && !c.clock().Before(c.retryAfter) {
		c.probing = true
		if err := submit(func() { c.run(probe) }); err != nil {
			c.probing = false
		}
	}
	return c.unsupported
}

func (c *Capability) run(probe func() (supported, conclusive bool)) {
	supported, conclusive := probe()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probing = false
	if conclusive {
		c.unsupported, c.checkedAt = !supported, c.clock()
	} else {
		c.retryAfter = c.clock().Add(InconclusiveRetry)
	}
}

// Probe dials every IPv6 target and the IPv4 control through the profile and
// reports whether IPv6 works and whether the answer is conclusive. The IPv6
// dials run through submit, so the device waits for them on close.
func Probe(ctx context.Context, submit func(func()) error, dial func(context.Context, string) (net.Conn, error)) (supported, conclusive bool) {
	results := make(chan bool, len(Targets))
	for _, target := range Targets {
		if err := submit(func() {
			// Send even when the probe panics, or the receive below never ends.
			result := false
			defer func() { results <- result }()
			result = reach(ctx, dial, target)
		}); err != nil {
			results <- false
		}
	}
	control := reach(ctx, dial, IPv4Target)
	for range Targets {
		if <-results {
			log.Debugf(Category, "[SOCKS5 IPv6] profile forwards IPv6 destinations")
			return true, true
		}
	}
	if !control {
		log.Debugf(Category, "[SOCKS5 IPv6] probe inconclusive: IPv4 control target did not answer either")
		return false, false
	}
	log.Infof(Category, "[SOCKS5 IPv6] profile does not forward IPv6 destinations; refusing IPv6 connections so applications use IPv4")
	return false, true
}

func reach(ctx context.Context, dial func(context.Context, string) (net.Conn, error), target string) bool {
	conn, err := dial(ctx, target)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	// A cancelled probe (Stop) must not wait for the read deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if strings.HasSuffix(target, ":443") {
		// Only reachability matters, not the certificate: a finished handshake
		// means the endpoint answered through the profile.
		return tls.Client(conn, &tls.Config{InsecureSkipVerify: true}).HandshakeContext(ctx) == nil //nolint:gosec // reachability probe, the certificate is not needed
	}
	if _, err := conn.Write([]byte(probeRequest)); err != nil {
		return false
	}
	buffer := make([]byte, 1)
	n, _ := conn.Read(buffer)
	return n > 0
}
