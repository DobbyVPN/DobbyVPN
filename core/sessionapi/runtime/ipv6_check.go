package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"core/ipv6probe"
	"core/log"
	"core/probe"
)

// ipv6Check finds out, for one protocol attempt, whether the profile's server
// forwards IPv6 (#341). It probes through the device's local SOCKS endpoint, so
// it works the same for every protocol. While the answer is "no IPv6", the
// packet stack refuses IPv6 connections at once and applications use IPv4.
type ipv6Check struct {
	proxyAddr  string
	ctx        context.Context
	cancel     context.CancelFunc
	capability ipv6probe.Capability
	mu         sync.Mutex
	closed     bool
	work       sync.WaitGroup
}

func newIPv6Check(proxyAddr string) *ipv6Check {
	ctx, cancel := context.WithCancel(context.Background())
	return &ipv6Check{proxyAddr: proxyAddr, ctx: ctx, cancel: cancel}
}

// unavailable never blocks; an unknown or stale answer starts a background
// probe, and IPv6 counts as available until a conclusive probe says otherwise.
func (c *ipv6Check) unavailable() bool {
	return c.capability.Unavailable(c.submit, c.probe)
}

func (c *ipv6Check) submit(work func()) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.work.Add(1)
	go func() {
		defer c.work.Done()
		defer func() {
			if value := recover(); value != nil {
				log.Errorf(category, "IPv6 check worker panic: %v", value)
			}
		}()
		work()
	}()
	return nil
}

func (c *ipv6Check) probe() (supported, conclusive bool) {
	ctx, cancel := context.WithTimeout(c.ctx, ipv6probe.ProbeTimeout)
	defer cancel()
	dial, err := probe.SOCKS5DialContext(c.proxyAddr, ipv6probe.ProbeTimeout)
	if err != nil {
		return false, false
	}
	return ipv6probe.Probe(ctx, c.submit, func(ctx context.Context, target string) (net.Conn, error) {
		return dial(ctx, "tcp", target)
	})
}

// stop cancels the probe and waits for it before the device closes.
func (c *ipv6Check) stop(ctx context.Context) error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	done := make(chan struct{})
	go func() {
		c.work.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.Join(fmt.Errorf("IPv6 check still running"), ctx.Err())
	}
}
