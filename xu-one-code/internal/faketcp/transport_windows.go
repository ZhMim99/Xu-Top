//go:build windows

package faketcp

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// isTransientSendError reports temporary WinDivert send failures that should
// be treated as packet loss. WinDivertSend failures on Windows are rare; the
// raw-socket ENOBUFS case that motivated this hook was observed on Linux.
func isTransientSendError(err error) bool {
	return false
}

// WinDivert 2.2.x bindings. Layout verified against windivert.h shipped in
// WinDivert-2.2.2-A:
//
//	typedef struct {
//	    INT64  Timestamp;
//	    UINT32 Layer:8; Event:8; Sniffed:1; Outbound:1; Loopback:1; Impostor:1;
//	           IPv6:1; IPChecksum:1; TCPChecksum:1; UDPChecksum:1; Reserved1:8;
//	    UINT32 Reserved2;
//	    union { ... UINT8 Reserved3[64]; };
//	} WINDIVERT_ADDRESS;   // 80 bytes, Outbound = bit 17, IPv6 = bit 20
//
// WinDivert 2.0/2.1 use a different, smaller WINDIVERT_ADDRESS and are NOT
// compatible with these constants. Use WinDivert 2.2.x only.
var (
	modWinDivert = syscall.NewLazyDLL("WinDivert.dll")
	procOpen     = modWinDivert.NewProc("WinDivertOpen")
	procRecv     = modWinDivert.NewProc("WinDivertRecv")
	procSend     = modWinDivert.NewProc("WinDivertSend")
	procShutdown = modWinDivert.NewProc("WinDivertShutdown")
	procClose    = modWinDivert.NewProc("WinDivertClose")
)

const (
	winDivertLayerNetwork = 0
	winDivertShutdownBoth = 3 // WINDIVERT_SHUTDOWN_RECV | WINDIVERT_SHUTDOWN_SEND
	winDivertOutboundBit  = 1 << 17
	winDivertIPv6Bit      = 1 << 20
	ipv4HeaderLen         = 20
	ipv6HeaderLen         = 40
)

type winDivertAddress struct {
	Timestamp int64
	Flags     uint32
	Reserved  uint32
	Data      [64]byte
}

func init() {
	if unsafe.Sizeof(winDivertAddress{}) != 80 {
		panic("faketcp: winDivertAddress is not 80 bytes")
	}
}

type windowsTransport struct {
	handle  uintptr
	isV6    bool
	local4  [4]byte
	local16 [16]byte
	pktBuf    []byte // scratch for outgoing IP packets; only used with PacketConn.mu held
	ipID      atomic.Uint32
	mux       *winMux
	in        chan winRecvSeg
	shared    bool
	localPort uint16
}

// Listen is not implemented on Windows: the server runs on Debian/Linux.
func Listen(ip net.IP, port int) (*PacketConn, error) {
	return nil, fmt.Errorf("%w: Listen is only implemented on Linux (run xuone-server on Linux)", ErrNotSupported)
}

// ListenWithOptions is Listen with extra options; also Linux-only.
func ListenWithOptions(ip net.IP, port int, opts Options) (*PacketConn, error) {
	return nil, fmt.Errorf("%w: Listen is only implemented on Linux (run xuone-server on Linux)", ErrNotSupported)
}

func newListenTransport(netip.Addr, uint16) (transport, error) {
	return nil, fmt.Errorf("%w: Listen is only implemented on Linux", ErrNotSupported)
}

// newDialTransport opens a WinDivert handle that captures inbound TCP segments
// coming from the server's fake TCP port to our chosen local port. Captured
// packets are diverted before the Windows TCP stack sees them, so the kernel
// never answers them with RST. Requires Administrator.
func newDialTransport(local, remote netip.AddrPort) (transport, error) {
	if local.Addr().Is6() != remote.Addr().Is6() {
		return nil, fmt.Errorf("faketcp: local %s and server %s are different address families", local.Addr(), remote.Addr())
	}
	return acquireSharedTransport(local, remote)
}

func (t *windowsTransport) sendSeg(dst netip.AddrPort, srcPort, dstPort uint16, seq, ack uint32, flags byte, payload []byte) error {
	if t.isV6 {
		return t.sendSeg6(dst, srcPort, dstPort, seq, ack, flags, payload)
	}
	total := ipv4HeaderLen + segmentSize(flags, len(payload))
	if total > len(t.pktBuf) {
		return fmt.Errorf("faketcp: packet of %d bytes does not fit the send buffer (%d)", total, len(t.pktBuf))
	}
	pkt := t.pktBuf[:total]
	dst4 := dst.Addr().As4()

	// IPv4 header (20 bytes, no options).
	pkt[0] = 0x45 // version 4, IHL 5
	pkt[1] = 0    // DSCP/ECN
	binary.BigEndian.PutUint16(pkt[2:4], uint16(total))
	binary.BigEndian.PutUint16(pkt[4:6], uint16(t.ipID.Add(1)))
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // DF
	pkt[8] = 64                                  // TTL
	pkt[9] = 6                                   // protocol TCP
	pkt[10], pkt[11] = 0, 0
	copy(pkt[12:16], t.local4[:])
	copy(pkt[16:20], dst4[:])
	binary.BigEndian.PutUint16(pkt[10:12], ipv4HeaderChecksum(pkt[:ipv4HeaderLen]))

	// TCP header + payload. Checksums are computed here, so the
	// WINDIVERT_ADDRESS checksum-valid bits stay 0 and the driver accepts them.
	seg := buildSegment(pkt[ipv4HeaderLen:], srcPort, dstPort, seq, ack, flags, defaultWindow, payload)
	binary.BigEndian.PutUint16(seg[16:18], tcpChecksum(t.local4, dst4, seg))

	addr := winDivertAddress{Flags: winDivertOutboundBit}
	return t.send(pkt, &addr)
}

// sendSeg6 builds an IPv6 header (40 bytes) + TCP segment and injects it as an
// outbound packet.
func (t *windowsTransport) sendSeg6(dst netip.AddrPort, srcPort, dstPort uint16, seq, ack uint32, flags byte, payload []byte) error {
	segLen := segmentSize(flags, len(payload))
	total := ipv6HeaderLen + segLen
	if total > len(t.pktBuf) {
		return fmt.Errorf("faketcp: packet of %d bytes does not fit the send buffer (%d)", total, len(t.pktBuf))
	}
	pkt := t.pktBuf[:total]
	dst16 := dst.Addr().As16()

	pkt[0] = 0x60 // version 6, traffic class 0, flow label 0
	pkt[1], pkt[2], pkt[3] = 0, 0, 0
	binary.BigEndian.PutUint16(pkt[4:6], uint16(segLen)) // payload length
	pkt[6] = 6                                          // next header: TCP
	pkt[7] = 64                                         // hop limit
	copy(pkt[8:24], t.local16[:])
	copy(pkt[24:40], dst16[:])

	seg := buildSegment(pkt[ipv6HeaderLen:], srcPort, dstPort, seq, ack, flags, defaultWindow, payload)
	binary.BigEndian.PutUint16(seg[16:18], tcpChecksum6(t.local16, dst16, seg))

	addr := winDivertAddress{Flags: winDivertOutboundBit | winDivertIPv6Bit}
	return t.send(pkt, &addr)
}

func (t *windowsTransport) send(pkt []byte, addr *winDivertAddress) error {
	var sent uint32
	r1, _, callErr := procSend.Call(t.handle,
		uintptr(unsafe.Pointer(&pkt[0])), uintptr(len(pkt)),
		uintptr(unsafe.Pointer(&sent)), uintptr(unsafe.Pointer(addr)))
	if r1 == 0 {
		return fmt.Errorf("faketcp: WinDivertSend: %w", callErr)
	}
	if int(sent) != len(pkt) {
		return fmt.Errorf("faketcp: WinDivertSend: short write %d/%d", sent, len(pkt))
	}
	return nil
}

// recvSeg waits for the next captured packet, strips the IP header and returns
// the TCP segment. The handle's filter already guarantees IPv4/IPv6 + TCP.
func (t *windowsTransport) recvSeg(buf []byte) (int, netip.Addr, error) {
	if t.shared && t.mux != nil {
		return t.recvShared(buf)
	}
	for {
		var addr winDivertAddress
		var n uint32
		r1, _, callErr := procRecv.Call(t.handle,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)),
			uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&addr)))
		if r1 == 0 {
			return 0, netip.Addr{}, fmt.Errorf("faketcp: WinDivertRecv: %w", callErr)
		}
		total := int(n)
		if t.isV6 {
			if total < ipv6HeaderLen+tcpHeaderLen || buf[0]>>4 != 6 || buf[6] != 6 {
				continue // not IPv6/TCP without extension headers
			}
			var src [16]byte
			copy(src[:], buf[8:24])
			segLen := total - ipv6HeaderLen
			copy(buf[:segLen], buf[ipv6HeaderLen:total])
			return segLen, netip.AddrFrom16(src), nil
		}
		if total < ipv4HeaderLen+tcpHeaderLen {
			continue
		}
		ihl := int(buf[0]&0x0f) * 4
		if buf[0]>>4 != 4 || ihl < ipv4HeaderLen || total < ihl+tcpHeaderLen || buf[9] != 6 {
			continue
		}
		var src [4]byte
		copy(src[:], buf[12:16])
		segLen := total - ihl
		copy(buf[:segLen], buf[ihl:total])
		return segLen, netip.AddrFrom4(src), nil
	}
}

func (t *windowsTransport) close() error {
	if t.shared && t.mux != nil {
		return t.releaseShared()
	}
	if t.handle == 0 {
		return nil
	}
	// Shutdown releases a WinDivertRecv blocked in readLoop; Close then
	// destroys the handle. Both return values are irrelevant on shutdown.
	procShutdown.Call(t.handle, winDivertShutdownBoth)
	procClose.Call(t.handle)
	t.handle = 0
	return nil
}
