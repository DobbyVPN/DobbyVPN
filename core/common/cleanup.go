package common

import (
	"context"
	"sync"
)

type cleanupAttempt struct {
	done chan struct{}
	err  error
}

// Cleanup keeps one cleanup worker owned across caller deadlines. A failed
// operation can be retried; a successful operation stays complete.
type Cleanup struct {
	mu      sync.Mutex
	attempt *cleanupAttempt
}

func (c *Cleanup) CloseContext(ctx context.Context, cleanup func() error) error {
	c.mu.Lock()
	a := c.attempt
	if a != nil {
		select {
		case <-a.done:
			if a.err != nil {
				a = nil
			}
		default:
		}
	}
	if a == nil {
		a = &cleanupAttempt{done: make(chan struct{})}
		c.attempt = a
		go func() { a.err = cleanup(); close(a.done) }()
	}
	c.mu.Unlock()
	select {
	case <-a.done:
		return a.err
	default:
	}
	select {
	case <-a.done:
		return a.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
