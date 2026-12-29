package protected_dialer

import (
	"net"
	"testing"
)

func TestTCP527(t *testing.T) {
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	c, e := net.Dial("tcp4", ln.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	peer, e := ln.Accept()
	if e != nil {
		t.Fatal(e)
	}
	defer peer.Close()
	syn, rtt := tcpInfo527(c)
	t.Log(syn, rtt)
	if syn != 0 || rtt < 0 {
		t.Fatal("TCP_INFO unavailable or loopback retransmission")
	}
}
