package protected_dialer

import (
	"context"
	"core/log"
	"net"
	"sync/atomic"
	"time"
)

var flowCounter atomic.Uint64

type outlineServerKey struct{}

func WithOutlineTiming(ctx context.Context, t *Timing) context.Context {
	return context.WithValue(ctx, outlineServerKey{}, t)
}

type Timing struct {
	id          uint64
	start       time.Time
	read, write atomic.Bool
}

func NewTiming() *Timing { return &Timing{id: flowCounter.Add(1), start: time.Now()} }
func (t *Timing) Mark(stage string) {
	if t == nil {
		return
	}
	log.Infof(Category, "diag527 id=%d stage=%s us=%d", t.id, stage, time.Since(t.start).Microseconds())
}
func (t *Timing) First(read bool, n int, err error) {
	if t == nil || n == 0 && err == nil {
		return
	}
	gate, stage := &t.write, "write"
	if read {
		gate, stage = &t.read, "read"
	}
	if gate.CompareAndSwap(false, true) {
		if n == 0 {
			stage += "_failed"
		}
		t.Mark(stage)
	}
}

var tcpInfo527 = func(net.Conn) (int, int) { return -1, -1 }

func snapshot527(ctx context.Context, conn net.Conn, start time.Time, protect int64) {
	elapsed := time.Since(start)
	t, _ := ctx.Value(outlineServerKey{}).(*Timing)
	if t == nil {
		if !isServerEndpoint(ctx) {
			return
		}
		t = NewTiming()
		t.start = start
	}
	syn, rtt := tcpInfo527(conn)
	log.Infof(Category, "diag527 id=%d stage=dial us=%d dial_us=%d protect_us=%d syn=%d rtt_us=%d", t.id, start.Add(elapsed).Sub(t.start).Microseconds(), elapsed.Microseconds(), protect, syn, rtt)
}
