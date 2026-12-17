package sessionapi

import (
	"context"
	"sync"
	"time"
)

const (
	// A preflight can be lost or abandoned before the app sends Configure.
	subscriptionReservationLifetime = 2 * time.Minute
	maxSubscriptionReservations     = 64
)

// SubscriptionRequests owns negotiated edited-URL requests in one iOS provider.
// A reservation is consumed exactly once, or removed by a matching revoke.
type SubscriptionRequests struct {
	mu      sync.Mutex
	pending map[string]time.Time
	active  map[string]context.CancelFunc
}

func (r *SubscriptionRequests) Reserve(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for key, expires := range r.pending {
		if !now.Before(expires) {
			delete(r.pending, key)
		}
	}
	if id == "" || len(r.pending)+len(r.active) >= maxSubscriptionReservations || r.active[id] != nil || !r.pending[id].IsZero() {
		return false
	}
	if r.pending == nil {
		r.pending = make(map[string]time.Time)
	}
	r.pending[id] = now.Add(subscriptionReservationLifetime)
	return true
}

func (r *SubscriptionRequests) Cancel(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, id)
	if cancel := r.active[id]; cancel != nil {
		cancel()
	}
}

func (r *SubscriptionRequests) Admit(ctx context.Context, id string) (context.Context, func(), bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	expires, reserved := r.pending[id]
	delete(r.pending, id)
	if !reserved || !time.Now().Before(expires) {
		return nil, nil, false
	}
	fetch, cancel := context.WithCancel(ctx)
	if r.active == nil {
		r.active = make(map[string]context.CancelFunc)
	}
	r.active[id] = cancel
	return fetch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		cancel()
		delete(r.active, id)
	}, true
}
