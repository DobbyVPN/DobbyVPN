package protected_dialer

import (
	"context"
	"errors"
)

// DialEach calls dial once per address in order until one succeeds. It returns
// the first success and stops; otherwise it returns the zero value and the
// joined failures.
//
// The caller context is checked before every attempt, so a cancellation that
// lands after a failed attempt never opens another socket; that cancellation is
// joined with the earlier failures so errors.Is sees both. An empty address
// list is an error, never a nil-success result.
func DialEach[A, T any](ctx context.Context, addresses []A, dial func(context.Context, A) (T, error)) (T, error) {
	var zero T
	if len(addresses) == 0 {
		return zero, errors.New("no resolved dial addresses")
	}
	var failures []error
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return zero, errors.Join(err, errors.Join(failures...))
		}
		result, err := dial(ctx, address)
		if err == nil {
			return result, nil
		}
		failures = append(failures, err)
	}
	return zero, errors.Join(failures...)
}
