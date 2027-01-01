//go:build !(android || ios)

package executor

import (
	"runtime"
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

// Keep only scalar metadata copied while the OS callback owns the row.
type addressNotice struct {
	atMS        int64
	kind, index uint32
	family      uint16
}

// networkEvents holds one pending reason. The first event arms a timer; events
// that arrive before it fires only upgrade the reason, and "wake" wins over a
// network change.
type networkEvents struct {
	mu            sync.Mutex
	pending       string
	first, last   time.Time
	notifications int
	notices       [8]addressNotice
	invalidate    func()
	arm           func(func())
	send          func(reason string)
}

// newNetworkEvents returns the emit function for OS watchers. Subscription
// invalidation is immediate; the health work still runs after the debounce.
func newNetworkEvents() func(reason string) {
	return newNetworkEventQueue().emit
}

func newNetworkEventQueue() *networkEvents {
	return desktopNetworkEvents(desktopProcessBinding(), func(flush func()) {
		time.AfterFunc(networkEventDebounce, flush)
	})
}

func desktopNetworkEvents(binding *mobilebinding.Binding, arm func(func())) *networkEvents {
	return &networkEvents{
		invalidate: binding.SubscriptionPathChanged,
		arm:        arm,
		send:       func(reason string) { sendNetworkEvent(binding, reason) },
	}
}

func (e *networkEvents) emit(reason string) {
	e.enqueue(reason, addressNotice{})
}

func (e *networkEvents) enqueue(reason string, notice addressNotice) {
	observed := time.Now()
	e.invalidate()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.notifications == 0 || observed.Before(e.first) {
		e.first = observed
	}
	if e.notifications == 0 || observed.After(e.last) {
		e.last = observed
	}
	if e.notifications < len(e.notices) {
		notice.atMS = observed.UnixMilli()
		e.notices[e.notifications] = notice
	}
	e.notifications++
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
	first, last, count := e.first, e.last, e.notifications
	notices := e.notices
	e.notifications = 0
	e.pending = ""
	e.mu.Unlock()
	e.send(reason)
	if runtime.GOOS == "windows" {
		log.Infof(desktopLogCategory, "network notification batch reason=%s count=%d first_unix_ms=%d last_unix_ms=%d", reason, count, first.UnixMilli(), last.UnixMilli())
		for _, n := range notices[:min(count, len(notices))] {
			log.Infof(desktopLogCategory, "network notice unix_ms=%d type=%d interface_index=%d family=%d", n.atMS, n.kind, n.index, n.family)
		}
	}
}

func sendNetworkEvent(binding *mobilebinding.Binding, reason string) {
	log.Infof(desktopLogCategory, "system event: %s", reason)
	if err := binding.DesktopNetworkEvent(reason); err != nil {
		log.Errorf(desktopLogCategory, "system event %s was not accepted: %v", reason, err)
	}
}
