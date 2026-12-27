package dnscache

import (
	"context"
	"core/log"
	"crypto/tls"
	"net"
	"net/http/httptrace"
	"runtime"
	"sync/atomic"
	"time"
)

type diagKey struct{}
type diagClock struct {
	id    uint64
	start time.Time
}

var diagSequence atomic.Uint64

func DiagStart(ctx context.Context) context.Context {
	if runtime.GOOS != "linux" || ctx.Value(diagKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, diagKey{}, diagClock{diagSequence.Add(1), time.Now()})
}
func DiagMark(ctx context.Context, stage string, ok bool) {
	if runtime.GOOS != "linux" {
		return
	}
	c, found := ctx.Value(diagKey{}).(diagClock)
	if !found {
		return
	}
	log.Infof(Category, "diag384 flow=%d phase=%s elapsed_us=%d ok=%t", c.id, stage, time.Since(c.start).Microseconds(), ok)
}
func DiagTCP(ctx context.Context, conn net.Conn, started time.Time, protectUS int64) {
	if runtime.GOOS != "linux" {
		return
	}
	c, found := ctx.Value(diagKey{}).(diagClock)
	if !found {
		return
	}
	now := time.Now()
	log.Infof(Category, "diag384 flow=%d phase=tcp elapsed_us=%d dial_us=%d protect_us=%d retrans=%d ok=%t", c.id, now.Sub(c.start).Microseconds(), now.Sub(started).Microseconds(), protectUS, diagRetrans(conn), conn != nil)
}
func DiagXray(ctx context.Context) context.Context {
	if runtime.GOOS != "linux" {
		return ctx
	}
	// Xray owns the handshake. Only report events actually exposed by the transport.
	mark := func(event string, ok bool) { log.Infof(Category, "diag384 phase=xray_%s ok=%t", event, ok) }
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { mark("connected", true) },
		TLSHandshakeStart:    func() { mark("tls_start", true) },
		TLSHandshakeDone:     func(_ tls.ConnectionState, err error) { mark("tls_done", err == nil) },
		GotFirstResponseByte: func() { mark("response_start", true) },
	})
}
