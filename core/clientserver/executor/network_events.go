//go:build !(android || ios)

package executor

import (
	"sync"
	"time"

	"core/log"
	"core/sessionapi/mobilebinding"
)

const (
	// One network change produces a burst of OS notifications that should reach
	// the core as a single event.
	networkEventDebounce = time.Second
	eventWake            = "wake"
	eventNetworkChanged  = "network_path_changed"
)

// networkEvents holds one pending reason. The first event arms a timer; events
// that arrive before it fires only upgrade the reason, and "wake" wins over a
// network change.
type networkEvents struct {
	mu         sync.Mutex
	pending    string
	invalidate func()
	arm        func(func())
	send       func(reason string)
}

// newNetworkEvents returns the emit function for OS watchers. Subscription
// invalidation is immediate; the health work still runs after the debounce.
func newNetworkEvents() func(reason string) {
	return desktopNetworkEvents(desktopProcessBinding(), func(flush func()) {
		time.AfterFunc(networkEventDebounce, flush)
	}).emit
}

func desktopNetworkEvents(binding *mobilebinding.Binding, arm func(func())) *networkEvents {
	return &networkEvents{
		invalidate: binding.SubscriptionPathChanged,
		arm:        arm,
		send:       func(reason string) { sendNetworkEvent(binding, reason) },
	}
}

func (e *networkEvents) emit(reason string) {
	e.invalidate()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pending == "" {
		e.pending = reason
		e.arm(e.flush)
	} else if reason == eventWake {
		e.pending = eventWake
	}
}

func (e *networkEvents) flush() {
	e.mu.Lock()
	reason := e.pending
	e.pending = ""
	e.mu.Unlock()
	e.send(reason)
}

func sendNetworkEvent(binding *mobilebinding.Binding, reason string) {
	log.Infof(desktopLogCategory, "system event: %s", reason)
	if err := binding.DesktopNetworkEvent(reason); err != nil {
		log.Errorf(desktopLogCategory, "system event %s was not accepted: %v", reason, err)
	}
}
