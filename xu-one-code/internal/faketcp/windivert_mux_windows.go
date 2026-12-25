//go:build windows

package faketcp

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"sync"
	"syscall"
	"unsafe"
)

// The client session pool opens up to 8 independent FakeTCP connections to the
// same server. Instead of one WinDivert handle and one blocking receive loop
// per session, a single shared handle captures all inbound segments from that
// server's fake port and demultiplexes them to sessions by local TCP port.
// Outbound segments from every session share the same handle too.
//
// This mirrors the shared per-NIC link design of high-throughput FakeTCP
// transports: fewer kernel handles, one receive goroutine, and less driver
// overhead under multi-session load.

type winRecvSeg struct {
	data []byte // TCP segment (no IP header), backed by winSegPool
	src  netip.Addr
	slot *[]byte
}

var winSegPool = sync.Pool{New: func() any { b := make([]byte, 2048); return &b }}

type winMuxKey struct {
	isV6       bool
	localIP    netip.Addr
	remoteIP   netip.Addr
	remotePort uint16
}

type winMux struct {
	key    winMuxKey
	handle uintptr
	mu     sync.Mutex
	ports  map[uint16]*windowsTransport
	closed bool
	done   chan struct{}
}

var (
	winMuxesMu sync.Mutex
	winMuxes   = make(map[winMuxKey]*winMux)
)

// acquireSharedTransport returns a windowsTransport bound to localPort that
// shares a WinDivert handle with every other session to the same server.
func acquireSharedTransport(local, remote netip.AddrPort) (*windowsTransport, error) {
	key := winMuxKey{
		isV6:       local.Addr().Is6(),
		localIP:    local.Addr().Unmap(),
		remoteIP:   remote.Addr().Unmap(),
		remotePort: remote.Port(),
	}
	winMuxesMu.Lock()
	defer winMuxesMu.Unlock()
	m := winMuxes[key]
	if m == nil {
		var err error
		m, err = newWinMux(key)
		if err != nil {
			return nil, err
		}
		winMuxes[key] = m
	}
	t := &windowsTransport{
		handle:  m.handle,
		isV6:    key.isV6,
		pktBuf:  make([]byte, ipv6HeaderLen+maxSegmentSize),
		mux:     m,
		in:      make(chan winRecvSeg, 2048),
		shared:  true,
	}
	t.ipID.Store(randomUint32())
	if key.isV6 {
		t.local16 = key.localIP.As16()
	} else {
		t.local4 = key.localIP.As4()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fmt.Errorf("faketcp: shared WinDivert link already closed")
	}
	if _, exists := m.ports[local.Port()]; exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("faketcp: local fake port %d already registered on shared link", local.Port())
	}
	m.ports[local.Port()] = t
	m.mu.Unlock()
	return t, nil
}

func newWinMux(key winMuxKey) (*winMux, error) {
	if err := modWinDivert.Load(); err != nil {
		return nil, fmt.Errorf("faketcp: load WinDivert.dll: %w (put WinDivert.dll and WinDivert64.sys next to the exe)", err)
	}
	var filter string
	if key.isV6 {
		filter = fmt.Sprintf("inbound and ipv6 and tcp and ipv6.SrcAddr == %s and tcp.SrcPort == %d",
			key.remoteIP, key.remotePort)
		if !key.localIP.IsUnspecified() {
			filter += fmt.Sprintf(" and ipv6.DstAddr == %s", key.localIP)
		}
	} else {
		filter = fmt.Sprintf("inbound and ip and tcp and ip.SrcAddr == %s and tcp.SrcPort == %d",
			key.remoteIP, key.remotePort)
		if !key.localIP.IsUnspecified() {
			filter += fmt.Sprintf(" and ip.DstAddr == %s", key.localIP)
		}
	}
	filterPtr, err := syscall.BytePtrFromString(filter)
	if err != nil {
		return nil, err
	}
	h, _, callErr := procOpen.Call(uintptr(unsafe.Pointer(filterPtr)), winDivertLayerNetwork, 0, 0)
	if h == 0 || h == ^uintptr(0) {
		return nil, fmt.Errorf("faketcp: WinDivertOpen(%q) failed: %v (run as Administrator; WinDivert 2.2 DLL and driver must be next to the exe)", filter, callErr)
	}
	m := &winMux{key: key, handle: h, ports: make(map[uint16]*windowsTransport), done: make(chan struct{})}
	go m.recvLoop()
	return m, nil
}

// recvLoop reads packets once for all sessions and dispatches them by the
// destination TCP port in the segment header.
func (m *winMux) recvLoop() {
	buf := make([]byte, 65535)
	for {
		var addr winDivertAddress
		var n uint32
		r1, _, _ := procRecv.Call(m.handle,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)),
			uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&addr)))
		if r1 == 0 {
			return
		}
		total := int(n)
		var src netip.Addr
		var segLen, segOff int
		var dstPort uint16
		if m.key.isV6 {
			if total < ipv6HeaderLen+tcpHeaderLen || buf[0]>>4 != 6 || buf[6] != 6 {
				continue
			}
			var b [16]byte
			copy(b[:], buf[8:24])
			src = netip.AddrFrom16(b)
			segOff = ipv6HeaderLen
			segLen = total - ipv6HeaderLen
			dstPort = binary.BigEndian.Uint16(buf[segOff+2 : segOff+4])
		} else {
			if total < ipv4HeaderLen+tcpHeaderLen {
				continue
			}
			ihl := int(buf[0]&0x0f) * 4
			if buf[0]>>4 != 4 || ihl < ipv4HeaderLen || total < ihl+tcpHeaderLen || buf[9] != 6 {
				continue
			}
			var b [4]byte
			copy(b[:], buf[12:16])
			src = netip.AddrFrom4(b)
			segOff = ihl
			segLen = total - ihl
			dstPort = binary.BigEndian.Uint16(buf[segOff+2 : segOff+4])
		}
		m.mu.Lock()
		t := m.ports[dstPort]
		m.mu.Unlock()
		if t == nil {
			continue
		}
		slotp := winSegPool.Get().(*[]byte)
		bufp := *slotp
		if len(bufp) < segLen {
			bufp = make([]byte, segLen)
			slotp = &bufp
		}
		seg := bufp[:segLen]
		copy(seg, buf[segOff:segOff+segLen])
		select {
		case t.in <- winRecvSeg{data: seg, src: src, slot: slotp}:
		default:
			// Session inbox full: drop; KCP/FEC recover the loss.
			winSegPool.Put(slotp)
		}
	}
}

func (t *windowsTransport) recvShared(buf []byte) (int, netip.Addr, error) {
	select {
	case item := <-t.in:
		n := copy(buf, item.data)
		winSegPool.Put(item.slot)
		return n, item.src, nil
	case <-t.mux.done:
		return 0, netip.Addr{}, fmt.Errorf("faketcp: WinDivert link closed")
	}
}

func (t *windowsTransport) releaseShared() error {
	m := t.mux
	if m == nil {
		return nil
	}
	m.mu.Lock()
	delete(m.ports, uint16(t.localPort))
	shouldClose := len(m.ports) == 0 && !m.closed
	if shouldClose {
		m.closed = true
	}
	m.mu.Unlock()
	if shouldClose {
		close(m.done)
		winMuxesMu.Lock()
		delete(winMuxes, m.key)
		winMuxesMu.Unlock()
		procShutdown.Call(m.handle, winDivertShutdownBoth)
		procClose.Call(m.handle)
	}
	return nil
}
