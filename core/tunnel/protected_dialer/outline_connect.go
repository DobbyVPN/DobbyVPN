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
const outlineConnectDelay = 300 * time.Millisecond

func outlineConnect(ctx context.Context, spare chan struct{}, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if until, ok := ctx.Deadline(); ok && time.Until(until) <= outlineConnectDelay {
		return dial(ctx)
	}
	type timing struct {
		begin, end, startedUs int64
		outcome               string
	}
	var primary, backup timing
	type result struct {
		timing
		conn  net.Conn
		err   error
		extra bool
	}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result, 2)
	run := func(extra bool) {
		startedAt := time.Now()
		begin := startedAt.Sub(start).Milliseconds()
		c, err := dial(attempt)
		end := time.Since(start).Milliseconds()
		outcome := "success"
		switch {
		case errors.Is(err, context.Canceled):
			outcome = "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "deadline"
		case err != nil:
			outcome = "error"
		}
		results <- result{timing{begin, end, startedAt.UnixMicro(), outcome}, c, err, extra}
	}
	timer := time.NewTimer(outlineConnectDelay)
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
			if r.extra {
				backup = r.timing
			} else {
				primary = r.timing
			}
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
		log.Infof(Category, "[Outline] delayed TCP connect extra_won=%t connected=%t elapsed_ms=%d primary_start_ms=%d primary_end_ms=%d primary_result=%s extra_start_ms=%d extra_end_ms=%d extra_result=%s primary_at_us=%d extra_at_us=%d",
			extraWon, winner != nil, time.Since(start).Milliseconds(),
			primary.begin, primary.end, primary.outcome, backup.begin, backup.end, backup.outcome, primary.startedUs, backup.startedUs)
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
