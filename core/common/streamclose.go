package common

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
)

// resetTexts are the platform error wordings a reset or aborted write can
// carry when it is not an errors.Is match. They stay in one place so every
// stream diagnostic classifies the same way.
// Stream error classes are fixed tokens: callers add dial and handshake at
// their own sites, and no record echoes the underlying error text.
const (
	StreamClassFin     = "fin"
	StreamClassRST     = "rst"
	StreamClassTimeout = "timeout"
	StreamClassClosed  = "closed"
	StreamClassError   = "error"
)

var resetTexts = []string{
	"connection reset by peer",
	"forcibly closed by the remote host",
	"aborted by the software in your host machine",
}

// StreamErrorClass classifies a terminal stream error for diagnostic records.
// The result is one of "fin", "rst", "timeout", "closed" or "error"; callers
// add "dial" and "handshake" at their dial sites. It never echoes the error's
// addresses or text.
func StreamErrorClass(err error) string {
	if err == nil {
		return StreamClassClosed
	}
	if errors.Is(err, io.EOF) {
		return StreamClassFin
	}
	if errors.Is(err, net.ErrClosed) {
		return StreamClassClosed
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return StreamClassRST
	}
	text := strings.ToLower(err.Error())
	for _, wording := range resetTexts {
		if strings.Contains(text, wording) {
			return StreamClassRST
		}
	}
	// The Timeout method is tested directly rather than through net.Error:
	// wrapped dial and socket deadline errors need only Timeout, not
	// Temporary.
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return StreamClassTimeout
	}
	return StreamClassError
}

// NoticeBudget bounds how many noteworthy diagnostic records one engine
// generation or device emits before they drop to debug, so a failure storm
// cannot flood the retained log.
type NoticeBudget struct {
	used  atomic.Int64
	limit int64
}

// NewNoticeBudget returns a budget that allows limit noteworthy records.
func NewNoticeBudget(limit int64) *NoticeBudget {
	return &NoticeBudget{limit: limit}
}

// Take reports whether the caller may log at its noteworthy level and whether
// this call is the one that exhausted the budget. A nil budget is unlimited.
func (b *NoticeBudget) Take() (ok, exhaustedNow bool) {
	if b == nil {
		return true, false
	}
	n := b.used.Add(1)
	return n <= b.limit, n == b.limit+1
}
