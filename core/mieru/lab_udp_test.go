package mieru

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"
)

// One authenticated SOCKS UDP association with one datagram per phase. No retries.
func udpCheck(addr net.Addr, user, pass string, transition ...func()) error {
	dst, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		return e
	}
	defer dst.Close()
	deadline := time.Now().Add(time.Second)
	dst.SetDeadline(deadline)
	ctl, e := net.DialTimeout("tcp", addr.String(), time.Until(deadline))
	if e != nil {
		return e
	}
	defer ctl.Close()
	ctl.SetDeadline(deadline)
	step := func(req, expected []byte) error {
		if _, e := ctl.Write(req); e != nil {
			return e
		}
		v := make([]byte, len(expected))
		if _, e := io.ReadFull(ctl, v); e != nil {
			return e
		}
		if !bytes.Equal(v, expected) {
			return fmt.Errorf("unexpected SOCKS response %x", v)
		}
		return nil
	}
	if e = step([]byte{5, 1, 2}, []byte{5, 2}); e != nil {
		return e
	}
	auth := append([]byte{1, byte(len(user))}, user...)
	auth = append(auth, byte(len(pass)))
	auth = append(auth, pass...)
	if e = step(auth, []byte{1, 0}); e != nil {
		return e
	}
	if e = step([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}, []byte{5, 0, 0, 1, 127, 0, 0, 1}); e != nil {
		return e
	}
	var port uint16
	if e = binary.Read(ctl, binary.BigEndian, &port); e != nil {
		return e
	}
	u, e := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
	if e != nil {
		return e
	}
	defer u.Close()
	u.SetDeadline(deadline)
	req := binary.BigEndian.AppendUint16([]byte{0, 0, 0, 1, 127, 0, 0, 1}, uint16(dst.LocalAddr().(*net.UDPAddr).Port))
	for phase := 0; phase <= len(transition); phase++ {
		if phase > 0 {
			transition[phase-1]()
			next := time.Now().Add(time.Second)
			u.SetDeadline(next)
			dst.SetDeadline(next)
		}
		req := append(req, byte('X'+phase))
		if _, e = u.Write(req); e != nil {
			return e
		}
		buf := make([]byte, 128)
		n, peer, e := dst.ReadFromUDP(buf)
		if e != nil {
			return e
		}
		if n != 1 || buf[0] != byte('X'+phase) || !peer.IP.IsLoopback() {
			return fmt.Errorf("invalid datagram")
		}
		if _, e = dst.WriteToUDP(buf[:n], peer); e != nil {
			return e
		}
		n, e = u.Read(buf)
		if e != nil {
			return e
		}
		if !bytes.Equal(buf[:n], req) {
			return fmt.Errorf("invalid relay reply")
		}
	}
	return nil
}
