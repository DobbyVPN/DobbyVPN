package trusttunnel

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"core/log"
	"core/trusttunnel/internal"
	tt "trusttunnel-go/manager"
)

// Only promote known native debug transitions. The native line can contain
// query names and upstream addresses. Never forward it to the info log.
var exchangeLine = regexp.MustCompile(`^DNS forwarder [^\r\n]{1,160}: \[([0-9]{1,20})\] Upstream \[-?[0-9]+\] \([^\r\n]*\) exchange (starting|done|timed out|retry starting|retry done)$`)

type exchangeTrace struct {
	mu      sync.Mutex
	queries map[string]int
	events  int
}

func (t *exchangeTrace) observe(line string) (queryID int, stage string) {
	if len(line) > 2048 || !strings.HasPrefix(line, "DNS forwarder ") {
		return 0, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.events >= 128 {
		return 0, ""
	}
	fields := exchangeLine.FindStringSubmatch(line)
	if fields == nil {
		return 0, ""
	}
	if t.queries == nil {
		t.queries = make(map[string]int)
	}
	id := t.queries[fields[1]]
	if id == 0 {
		id = len(t.queries) + 1
		t.queries[fields[1]] = id
	}
	t.events++
	return id, strings.ReplaceAll(fields[2], " ", "_")
}

func nativeLogCallback(level tt.LogLevel) tt.LogFunc {
	if level != tt.LogDebug {
		return internal.LogFunc
	}
	var trace exchangeTrace
	start := time.Now()
	return func(l tt.LogLevel, line string) {
		if l == tt.LogDebug || l == tt.LogTrace {
			if id, stage := trace.observe(line); id != 0 {
				log.Infof("trusttunnel", "[TrustTunnel] DNS upstream query=%d stage=%s level=%d session_us=%d", id, stage, l, time.Since(start).Microseconds())
			}
		}
		if l >= tt.LogDebug {
			return
		}
		internal.LogFunc(l, line)
	}
}
