package tunnel

import (
	"sync"
	"sync/atomic"
	"time"

	"core/log"
)

// sessionTrafficLogInterval is the periodic totals cadence for a live engine.
// Tests inject their own tick channel into run instead of changing it.
const sessionTrafficLogInterval = 30 * time.Second

// sessionTraffic accumulates one engine's proxied bytes for its whole
// lifetime, across protocol attempts, so a maintainer can correlate a failure
// with transfer volume.
type sessionTraffic struct {
	up, down atomic.Int64

	session           string
	networkGeneration uint64
	started           time.Time

	startOnce  sync.Once
	finishOnce sync.Once
	done       chan struct{}
	joined     chan struct{}
}

// start begins the periodic totals record after the platform engine has
// accepted ownership. It is safe to call more than once.
func (s *sessionTraffic) start() {
	if s == nil {
		return
	}
	s.startOnce.Do(func() {
		s.started = time.Now()
		s.done = make(chan struct{})
		s.joined = make(chan struct{})
		ticker := time.NewTicker(sessionTrafficLogInterval)
		go func() {
			defer ticker.Stop()
			defer close(s.joined)
			s.run(ticker.C)
		}()
	})
}

// run writes periodic totals until done closes. Zero totals are written too:
// a flat pair of records is the throughput-drop signal.
func (s *sessionTraffic) run(ticks <-chan time.Time) {
	for {
		select {
		case <-s.done:
			return
		case <-ticks:
			s.periodic()
		}
	}
}

// periodic writes the current totals so a tick and a direct observation share
// one format.
func (s *sessionTraffic) periodic() {
	log.Infof(Category, "[Router] session traffic session=%s network_generation=%d bytesUp=%d bytesDown=%d",
		s.session, s.networkGeneration, s.up.Load(), s.down.Load())
}

// finish stops the periodic records, joins the ticker, and writes the one
// final totals record. A failed engine shutdown leaves it uncalled so a
// successful cleanup retry keeps the complete totals.
func (s *sessionTraffic) finish() {
	if s == nil {
		return
	}
	s.finishOnce.Do(func() {
		if s.started.IsZero() {
			// The platform engine never accepted ownership, so there is no
			// session whose totals a final record could describe.
			return
		}
		if s.done != nil {
			close(s.done)
			<-s.joined
		}
		log.Infof(Category, "[Router] session traffic end session=%s network_generation=%d bytesUp=%d bytesDown=%d duration=%s",
			s.session, s.networkGeneration, s.up.Load(), s.down.Load(), time.Since(s.started))
	})
}
