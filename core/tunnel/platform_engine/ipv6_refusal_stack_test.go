package platform_engine

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	stackAdapter "github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// ipv6Transport stands for the router of an attempt whose profile does or does
// not carry IPv6.
type ipv6Transport struct {
	refuse    bool
	tcpServed atomic.Int32
	udpServed atomic.Int32
}

func (h *ipv6Transport) RejectTCP(dst netip.AddrPort) bool { return h.refuse && dst.Addr().Is6() }
func (h *ipv6Transport) RejectUDP(dst netip.AddrPort) bool { return h.refuse && dst.Addr().Is6() }
func (h *ipv6Transport) HandleTCP(conn stackAdapter.TCPConn) {
	h.tcpServed.Add(1)
	_ = conn.Close()
}
func (h *ipv6Transport) HandleUDP(conn stackAdapter.UDPConn) {
	h.udpServed.Add(1)
	_ = conn.Close()
}

var (
	appIPv6      = tcpip.AddrFromSlice(netip.MustParseAddr("fd00:dbb::2").AsSlice())
	resolverIPv6 = tcpip.AddrFromSlice(netip.MustParseAddr("2620:fe::fe").AsSlice())
)

func ipv6Packet(protocol tcpip.TransportProtocolNumber, transport []byte) *stack.PacketBuffer {
	packet := make([]byte, header.IPv6MinimumSize+len(transport))
	header.IPv6(packet).Encode(&header.IPv6Fields{
		PayloadLength:     uint16(len(transport)),
		TransportProtocol: protocol,
		HopLimit:          64,
		SrcAddr:           appIPv6,
		DstAddr:           resolverIPv6,
	})
	copy(packet[header.IPv6MinimumSize:], transport)
	return stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
}

func ipv6DNSDatagram() *stack.PacketBuffer {
	payload := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0, 2, 'y', 'a', 2, 'r', 'u', 0, 0, 28, 0, 1}
	datagram := make([]byte, header.UDPMinimumSize+len(payload))
	udp := header.UDP(datagram)
	udp.Encode(&header.UDPFields{SrcPort: 50000, DstPort: 53, Length: uint16(len(datagram))})
	copy(datagram[header.UDPMinimumSize:], payload)
	sum := header.PseudoHeaderChecksum(header.UDPProtocolNumber, appIPv6, resolverIPv6, uint16(len(datagram)))
	sum = checksum(payload, sum)
	udp.SetChecksum(^udp.CalculateChecksum(sum))
	return ipv6Packet(header.UDPProtocolNumber, datagram)
}

func ipv6SYN() *stack.PacketBuffer {
	segment := make([]byte, header.TCPMinimumSize)
	tcp := header.TCP(segment)
	tcp.Encode(&header.TCPFields{SrcPort: 40000, DstPort: 443, SeqNum: 1, DataOffset: header.TCPMinimumSize, Flags: header.TCPFlagSyn, WindowSize: 65535})
	sum := header.PseudoHeaderChecksum(header.TCPProtocolNumber, appIPv6, resolverIPv6, header.TCPMinimumSize)
	tcp.SetChecksum(^tcp.CalculateChecksum(sum))
	return ipv6Packet(header.TCPProtocolNumber, segment)
}

func checksum(b []byte, initial uint16) uint16 {
	sum := uint32(initial)
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return uint16(sum)
}

// sendIPv6 sends one packet from an application into a stack built like the
// tunnel's and returns the stack's answer, or nil.
func sendIPv6(t *testing.T, handler *ipv6Transport, packet *stack.PacketBuffer) []byte {
	t.Helper()
	ep := channel.New(16, TunnelMTU, "")
	s, err := createStack(ep, handler, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ep.InjectInbound(header.IPv6ProtocolNumber, packet)
	packet.DecRef()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	answer := ep.ReadContext(ctx)
	if answer == nil {
		return nil
	}
	defer answer.DecRef()
	return answer.ToView().AsSlice()
}

// A profile whose server has no IPv6: the stack answers an IPv6 DNS query with
// ICMPv6 "port unreachable" and an IPv6 SYN with a reset, at once, so DNS
// clients, QUIC and browsers move on to IPv4; nothing reaches the transport.
func TestStackRefusesIPv6AtOnceWhenTheProfileHasNoIPv6(t *testing.T) {
	handler := &ipv6Transport{refuse: true}
	answer := sendIPv6(t, handler, ipv6DNSDatagram())
	if answer == nil {
		t.Fatal("an IPv6 DNS query got no answer from the stack")
	}
	ip := header.IPv6(answer)
	icmp := header.ICMPv6(ip.Payload())
	if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.ICMPv6ProtocolNumber || icmp.Type() != header.ICMPv6DstUnreachable || icmp.Code() != header.ICMPv6PortUnreachable {
		t.Fatalf("want ICMPv6 port unreachable, got protocol=%d type=%d code=%d", ip.NextHeader(), icmp.Type(), icmp.Code())
	}

	answer = sendIPv6(t, handler, ipv6SYN())
	if answer == nil {
		t.Fatal("an IPv6 SYN got no answer from the stack")
	}
	tcp := header.TCP(header.IPv6(answer).Payload())
	if tcp.Flags()&header.TCPFlagRst == 0 {
		t.Fatalf("want a reset for the IPv6 SYN, got flags %v", tcp.Flags())
	}
	if handler.udpServed.Load() != 0 || handler.tcpServed.Load() != 0 {
		t.Fatal("refused IPv6 traffic must not reach the transport")
	}
}

// A profile whose server carries IPv6: IPv6 UDP and TCP reach the transport.
func TestStackPassesIPv6WhenTheProfileCarriesIt(t *testing.T) {
	handler := &ipv6Transport{refuse: false}
	if answer := sendIPv6(t, handler, ipv6DNSDatagram()); answer != nil {
		t.Fatalf("an accepted IPv6 datagram must not be answered by the stack: % x", answer[:8])
	}
	if handler.udpServed.Load() != 1 {
		t.Fatal("the IPv6 datagram must reach the transport")
	}
	answer := sendIPv6(t, handler, ipv6SYN())
	if answer == nil {
		t.Fatal("an accepted IPv6 SYN got no answer")
	}
	// The stack accepts the connection for the transport: SYN-ACK, no reset.
	if flags := header.TCP(header.IPv6(answer).Payload()).Flags(); flags&header.TCPFlagRst != 0 || flags&(header.TCPFlagSyn|header.TCPFlagAck) != header.TCPFlagSyn|header.TCPFlagAck {
		t.Fatalf("want SYN-ACK for an accepted IPv6 SYN, got flags %v", flags)
	}
}

// A flow accepted while the check was still running, then closed once IPv6 is
// refused: the application's next datagram on the same addresses opens a new
// flow, which the stack answers with "unreachable".
func TestNextDatagramAfterAClosedFlowGetsUnreachable(t *testing.T) {
	handler := &ipv6Transport{refuse: false}
	ep := channel.New(16, TunnelMTU, "")
	s, err := createStack(ep, handler, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := ipv6DNSDatagram()
	ep.InjectInbound(header.IPv6ProtocolNumber, first)
	first.DecRef()
	if handler.udpServed.Load() != 1 {
		t.Fatal("the first datagram must reach the transport") // HandleUDP closes it at once
	}
	handler.refuse = true // the check finished: no IPv6
	second := ipv6DNSDatagram()
	ep.InjectInbound(header.IPv6ProtocolNumber, second)
	second.DecRef()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	answer := ep.ReadContext(ctx)
	if answer == nil {
		t.Fatal("the next datagram got no answer")
	}
	defer answer.DecRef()
	icmp := header.ICMPv6(header.IPv6(answer.ToView().AsSlice()).Payload())
	if icmp.Type() != header.ICMPv6DstUnreachable || icmp.Code() != header.ICMPv6PortUnreachable {
		t.Fatalf("want ICMPv6 port unreachable, got type=%d code=%d", icmp.Type(), icmp.Code())
	}
}
