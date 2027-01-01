package protected_dialer

import (
	"context"
	"errors"
	"net"
	"time"

	"core/log"
)

// The second socket must fit the original deadline. Only the returned
// socket reaches the transport, before any stream headers or payload are written.
const spareConnectDelay = 300 * time.Millisecond

func outlineConnect(ctx context.Context, spare chan struct{}, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	return ConnectWithSpare(ctx, spare, dial, "Outline")
}

// ConnectWithSpare races at most one extra protected TCP connection per
// provider. The caller must not send stream data until this returns.
func ConnectWithSpare(ctx context.Context, spare chan struct{}, dial func(context.Context) (net.Conn, error), transport string) (net.Conn, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if until, ok := ctx.Deadline(); ok && time.Until(until) <= spareConnectDelay {
		return dial(ctx)
	}
	type result struct {
		conn  net.Conn
		err   error
		extra bool
	}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result, 2)
	run := func(extra bool) {
		c, err := dial(attempt)
		results <- result{c, err, extra}
	}
	timer := time.NewTimer(spareConnectDelay)
	defer timer.Stop()
	go run(false)
	pending := 1
	var winner net.Conn
	var failures error
	var extraWon, started bool
	for pending > 0 {
		select {
		case <-timer.C:
			if ctx.Err() != nil || len(results) != 0 {
				continue
			}
			select {
			case spare <- struct{}{}:
				started = true
				pending++
				go run(true)
			default:
			}
		case r := <-results:
			pending--
			if winner == nil && r.err == nil && ctx.Err() == nil {
				winner = r.conn
				extraWon = r.extra
				cancel()
			} else {
				if r.conn != nil {
					_ = r.conn.Close()
				}
				if failures == nil {
					failures = r.err
				} else if r.err != nil {
					failures = errors.Join(failures, r.err)
				}
			}
		}
	}
	if started {
		<-spare
		log.Infof(Category, "[%s] delayed TCP connect extra_won=%t connected=%t elapsed_ms=%d", transport, extraWon, winner != nil, time.Since(start).Milliseconds())
	}
	if err := ctx.Err(); err != nil {
		if winner != nil {
			_ = winner.Close()
		}
		return nil, err
	}
	if winner != nil {
		return winner, nil
	}
	return nil, failures
}
