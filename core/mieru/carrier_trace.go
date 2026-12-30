package mieru

import (
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"core/log"
)

// Per-device budget. IDs are local to this process and independent of addresses.
var carrierSequence atomic.Uint64

type carrierBudget struct{ events, normalOpens, slowOpens atomic.Uint64 }
type carrierTrace struct {
	net.PacketConn
	budget           *carrierBudget
	id               uint64
	start            time.Time
	writes, failures atomic.Uint64
	failed           atomic.Bool
}

func (b *carrierBudget) wrap(pc net.PacketConn) net.PacketConn {
	return &carrierTrace{PacketConn: pc, budget: b, id: carrierSequence.Add(1), start: time.Now()}
}

func (c *carrierTrace) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(p, addr)
	if fields := c.observeWrite(err); fields != nil {
		log.Info("mieru", "UDP carrier write", fields)
	}
	return n, err
}

func (c *carrierTrace) observeWrite(err error) map[string]any {
	write := c.writes.Add(1)
	stage := "first_write"
	var code syscall.Errno
	if err != nil {
		c.failed.Store(true)
		if c.failures.Add(1) > 8 {
			return nil
		}
		stage = "write_failed"
		errors.As(err, &code)
	} else if c.failed.Swap(false) {
		stage = "write_resumed"
	} else if write != 1 {
		return nil
	}
	if c.budget.events.Add(1) > 128 {
		return nil
	}
	return map[string]any{"carrier_id": c.id, "carrier_age_ms": time.Since(c.start).Milliseconds(), "write_number": write, "stage": stage, "errno": uint64(code)}
}

func (c *carrierTrace) UDPPathSessionEnded(reason string, remaining int, err error) {
	if c.budget.events.Add(1) > 128 {
		return
	}
	result := "clean"
	if err != nil {
		result = failureReason("session", err)
	}
	log.Info("mieru", "UDP carrier session ended", map[string]any{"carrier_id": c.id, "remaining_sessions": remaining, "exclusion": reason, "result": result})
}

// Log one summary per opening, reserving a separate budget for delayed opens.
func (c *carrierTrace) UDPOpenTiming(start int64, sends int, initial, timer, retry, reply, ack int64, reason string) {
	budget := &c.budget.normalOpens
	if sends > 1 || ack < 0 || ack >= 500000 {
		budget = &c.budget.slowOpens
	}
	if budget.Add(1) > 128 {
		return
	}
	log.Info("mieru", "UDP session opening", map[string]any{
		"carrier_id": c.id, "first_write_unix_us": start, "write_attempts": sends,
		"initial_rto_us": initial, "retry_threshold_us": timer, "first_retry_us": retry,
		"first_response_us": reply, "ack_us": ack, "retry_reason": reason,
	})
}
