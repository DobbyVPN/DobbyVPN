package common

import (
	"context"
	"errors"
	"net"
	"time"
)

// SetupTimeout bounds transport establishment, never the lifetime of a stream.
const SetupTimeout = 16 * time.Second

func SetupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, SetupTimeout)
}

// DialCandidates preserves answer order while reserving time for every answer.
// A caller without a deadline still gets a finite overall connection budget.
func DialCandidates[T any](parent context.Context, candidates []T, dial func(context.Context, T) (net.Conn, error)) (net.Conn, error) {
	ctx, finish := SetupContext(parent)
	defer finish()
	deadline, _ := ctx.Deadline()
	var failures []error
	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(append(failures, err)...)
		}
		budget := time.Until(deadline) / time.Duration(len(candidates)-i)
		attempt, cancel := context.WithTimeout(ctx, budget)
		conn, err := dial(attempt, candidate)
		if err == nil && attempt.Err() != nil {
			err = errors.Join(attempt.Err(), conn.Close())
		}
		cancel()
		if err == nil {
			return conn, nil
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return nil, errors.New("no dial candidates")
	}
	return nil, errors.Join(failures...)
}
