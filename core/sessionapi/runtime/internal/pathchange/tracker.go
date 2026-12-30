// Package pathchange records confirmed Windows physical route observations.
package pathchange

import "sync"

type Tracker struct {
	mu          sync.Mutex
	seq         uint64
	initialized bool
	v4, v6      uint64
	listeners   map[*listener]struct{}
}
type listener struct{ changed func() }

// Watch scopes a notification to the active attempt. A stale detach cannot
// remove a newer registration. Callbacks must not re-enter the tracker.
func (t *Tracker) Watch(fn func()) func() {
	l := &listener{fn}
	t.mu.Lock()
	if t.listeners == nil {
		t.listeners = make(map[*listener]struct{})
	}
	t.listeners[l] = struct{}{}
	t.mu.Unlock()
	return func() { t.mu.Lock(); delete(t.listeners, l); t.mu.Unlock() }
}

// Observe is called only on a successful route snapshot or confirmed loss
// of all default routes (0,0). Ignore out-of-order concurrent lookups.
func (t *Tracker) Observe(seq, v4, v6 uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq <= t.seq {
		return
	}
	changed := t.initialized && (v4 != t.v4 || v6 != t.v6)
	t.seq, t.v4, t.v6, t.initialized = seq, v4, v6, true
	if changed {
		for l := range t.listeners {
			l.changed()
		}
	}
}
