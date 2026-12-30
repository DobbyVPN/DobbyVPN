package outline

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// Reproduce a still-running UDP dial at the instant TCP wins. A channel,
// not a scheduler deadline, controls when the losing dial can return.
func TestLab527RelayJoin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	q := new(dns.Msg).SetQuestion("lab.invalid.", dns.TypeAAAA)
	data, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	canceled := make(chan struct{})
	done := make(chan string, 1)
	dial := func(c context.Context, n, _ string) (net.Conn, error) {
		if n == "udp" {
			<-c.Done()
			close(canceled)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, c.Err()
		}
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			peer := &dns.Conn{Conn: b}
			msg, e := peer.ReadMsg()
			if e == nil {
				_ = peer.WriteMsg(new(dns.Msg).SetReply(msg))
			}
		}()
		return a, nil
	}
	go func() {
		_, n, e := resolveRelayDNS(ctx, dial, "lab.invalid:53", q, data, 512)
		if e != nil {
			n = e.Error()
		}
		done <- n
	}()
	select {
	case <-ctx.Done():
		t.Fatal("no winner")
	case <-canceled:
	}
	select {
	case n := <-done:
		t.Fatalf("already returned %s", n)
	case <-time.After(800 * time.Millisecond):
	}
	close(release)
	select {
	case n := <-done:
		if n != "tcp" {
			t.Fatal(n)
		}
	case <-ctx.Done():
		t.Fatal("join stuck")
	}
}

func TestLab527Tag(t *testing.T) {
	if r := trace527For("lleakbeforex-6-11111111111111111111111111111111.example.com."); r == nil || r.tag != "3597e61afba76ae4" {
		t.Fatal("tag mismatch")
	}
	if trace527For("example.com.") != nil {
		t.Fatal("non-probe")
	}
}
