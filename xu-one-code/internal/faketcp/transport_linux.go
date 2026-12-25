//go:build linux

package faketcp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// isTransientSendError reports raw-socket send failures that represent
// temporary kernel buffer pressure and should be treated as packet loss (or
// retried briefly) rather than fatal connection errors.
func isTransientSendError(err error) bool {
	return errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.ENOMEM)
}

// linuxTransport sends and receives raw TCP packets through an
// AF_INET/AF_INET6 SOCK_RAW socket with IPPROTO_TCP. The kernel strips the IP
// header on receive (verified for IPv4 with Go 1.23 on Linux 6.6; IPv6 raw
// sockets on Linux never deliver the IPv6 header) and builds it on send.
type linuxTransport struct {
	conn    *net.IPConn
	isV6    bool
	local4  [4]byte
	local16 [16]byte
	segBuf  []byte // scratch buffer for outgoing segments; only used with PacketConn.mu held

	// Batching: every outgoing segment is copied into a pooled buffer and
	// queued; batchLoop drains up to linuxSendBatch segments per sendmmsg call.
	// This removes one raw-socket syscall per KCP segment on the server.
	batch4   *ipv4.PacketConn
	batch6   *ipv6.PacketConn
	outq     chan linuxOutSeg
	done     chan struct{}
	closeOne sync.Once

	// Receive batching: ReadBatch (recvmmsg on Linux) drains up to
	// linuxRecvBatch raw segments per syscall into preallocated buffers.
	// Each buffer is large enough for an IPv4 header + TCP header + max
	// FakeTCP segment.
	rxBufs [][]byte
	rx4    []ipv4.Message
	rx6    []ipv6.Message
}

type linuxOutSeg struct {
	dst  [16]byte
	data []byte
	slot *[]byte
}

const (
	linuxSendBatch    = 64
	linuxSendQueueCap = 8192
	linuxRecvBatch    = 32
	linuxRecvBufSize  = 2048
)

var linuxSegPool = sync.Pool{New: func() any { b := make([]byte, maxSegmentSize); return &b }}

// Listen opens a fake TCP listener on ip:port. On Linux it is a raw
// ip4:tcp / ip6:tcp socket bound to ip and requires root or CAP_NET_RAW.
func Listen(ip net.IP, port int) (*PacketConn, error) {
	return ListenWithOptions(ip, port, Options{})
}

// ListenWithOptions is Listen with handshake hygiene / pre-auth options.
func ListenWithOptions(ip net.IP, port int, opts Options) (*PacketConn, error) {
	if ip4 := ip.To4(); ip4 != nil {
		var b [4]byte
		copy(b[:], ip4)
		return listen(netip.AddrFrom4(b), port, opts)
	}
	if len(ip) == net.IPv6len {
		if ip16 := ip.To16(); ip16 != nil {
			var b [16]byte
			copy(b[:], ip16)
			return listen(netip.AddrFrom16(b), port, opts)
		}
	}
	return nil, errors.New("faketcp: Listen requires an IPv4 or IPv6 address")
}

func newListenTransport(ip netip.Addr, port uint16) (transport, error) {
	return newLinuxTransport(ip, port)
}

func newDialTransport(local, _ netip.AddrPort) (transport, error) {
	return newLinuxTransport(local.Addr(), local.Port())
}

func newLinuxTransport(localIP netip.Addr, localPort uint16) (*linuxTransport, error) {
	network := "ip4:tcp"
	if localIP.Is6() {
		network = "ip6:tcp"
	}
	conn, err := net.ListenIP(network, &net.IPAddr{IP: net.IP(localIP.AsSlice())})
	if err != nil {
		return nil, fmt.Errorf("faketcp: open raw %s socket on %s: %w (needs root or CAP_NET_RAW)", network, localIP, err)
	}
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(4 << 20)
	t := &linuxTransport{conn: conn, isV6: localIP.Is6(), segBuf: make([]byte, maxSegmentSize), outq: make(chan linuxOutSeg, linuxSendQueueCap), done: make(chan struct{})}
	t.rxBufs = make([][]byte, linuxRecvBatch)
	for i := range t.rxBufs {
		t.rxBufs[i] = make([]byte, linuxRecvBufSize)
	}
	if t.isV6 {
		t.batch6 = ipv6.NewPacketConn(conn)
		t.rx6 = make([]ipv6.Message, linuxRecvBatch)
		for i := range t.rx6 {
			t.rx6[i].Buffers = [][]byte{t.rxBufs[i]}
		}
	} else {
		t.batch4 = ipv4.NewPacketConn(conn)
		t.rx4 = make([]ipv4.Message, linuxRecvBatch)
		for i := range t.rx4 {
			t.rx4[i].Buffers = [][]byte{t.rxBufs[i]}
		}
	}
	go t.batchLoop()
	if t.isV6 {
		copy(t.local16[:], localIP.AsSlice())
	} else {
		t.local4 = localIP.As4()
		// The classic BPF filter below is written for the IPv4 header layout
		// (verified for ip4:tcp). IPv6 segments are filtered by destination
		// port in PacketConn.handleSegment instead.
		if err := attachPortFilter(conn, localPort); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("faketcp: attach BPF filter for tcp dst port %d: %w", localPort, err)
		}
	}
	return t, nil
}

// attachPortFilter installs a classic BPF program on the raw socket that keeps
// only IPv4 TCP segments whose destination port equals port. Without it the
// socket receives every TCP segment addressed to the host. On an
// AF_INET/SOCK_RAW socket the filter sees the packet starting at the IPv4
// header (verified on Linux 6.6).
func attachPortFilter(conn *net.IPConn, port uint16) error {
	prog := []syscall.SockFilter{
		{Code: 0x30, K: 9},                          // ldb  [9]              ; ip protocol
		{Code: 0x15, Jt: 0, Jf: 4, K: 6},            // jeq  #6               ; TCP?
		{Code: 0xb1, K: 0},                          // ldxb 4*([0]&0xf)      ; IP header length
		{Code: 0x48, K: 2},                          // ldh  [x+2]            ; TCP destination port
		{Code: 0x15, Jt: 1, Jf: 0, K: uint32(port)}, // jeq  #port
		{Code: 0x06, K: 0},                          // ret  #0               ; drop
		{Code: 0x06, K: 0x00040000},                 // ret  #262144          ; accept
	}
	fprog := struct {
		Len    uint16
		_      [6]byte
		Filter *syscall.SockFilter
	}{Len: uint16(len(prog)), Filter: &prog[0]}
	rc, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := rc.Control(func(fd uintptr) {
		_, _, errno := syscall.Syscall6(syscall.SYS_SETSOCKOPT, fd,
			syscall.SOL_SOCKET, syscall.SO_ATTACH_FILTER,
			uintptr(unsafe.Pointer(&fprog)), unsafe.Sizeof(fprog), 0)
		if errno != 0 {
			sockErr = errno
		}
	}); err != nil {
		return err
	}
	return sockErr
}

func (t *linuxTransport) sendSeg(dst netip.AddrPort, srcPort, dstPort uint16, seq, ack uint32, flags byte, payload []byte) error {
	seg := buildSegment(t.segBuf, srcPort, dstPort, seq, ack, flags, defaultWindow, payload)
	var dst16 [16]byte
	if t.isV6 {
		d := dst.Addr().As16()
		binary.BigEndian.PutUint16(seg[16:18], tcpChecksum6(t.local16, d, seg))
		copy(dst16[:], d[:])
	} else {
		d := dst.Addr().As4()
		binary.BigEndian.PutUint16(seg[16:18], tcpChecksum(t.local4, d, seg))
		copy(dst16[:4], d[:])
	}
	bufp := linuxSegPool.Get().(*[]byte)
	buf := (*bufp)[:len(seg)]
	copy(buf, seg)
	select {
	case t.outq <- linuxOutSeg{dst: dst16, data: buf, slot: bufp}:
		return nil
	default:
		linuxSegPool.Put(bufp)
		// Queue full: report transient pressure so the sender treats this
		// segment as lost (KCP will retransmit) instead of blocking the lock.
		return syscall.ENOBUFS
	}
}

// batchLoop coalesces queued segments into as few sendmmsg calls as possible.
// Transmit errors are intentionally ignored: FakeTCP is an unreliable datagram
// layer and KCP/FEC recover lost segments.
func (t *linuxTransport) batchLoop() {
	if t.isV6 {
		msgs := make([]ipv6.Message, 0, linuxSendBatch)
		slots := make([]*[]byte, 0, linuxSendBatch)
		addrs := make([]net.IPAddr, 0, linuxSendBatch)
		for {
			select {
			case <-t.done:
				return
			case first := <-t.outq:
				msgs = msgs[:0]
				slots = slots[:0]
				addrs = addrs[:0]
				{
					var a [16]byte
					a = first.dst
					addrs = append(addrs, net.IPAddr{IP: a[:]})
					msgs = append(msgs, ipv6.Message{Buffers: [][]byte{first.data}, Addr: &addrs[len(addrs)-1]})
					slots = append(slots, first.slot)
				}
			drain:
				for len(msgs) < linuxSendBatch {
					select {
					case s := <-t.outq:
						var a [16]byte
						a = s.dst
						addrs = append(addrs, net.IPAddr{IP: a[:]})
						msgs = append(msgs, ipv6.Message{Buffers: [][]byte{s.data}, Addr: &addrs[len(addrs)-1]})
						slots = append(slots, s.slot)
					default:
						break drain
					}
				}
				sendAll6(t.batch6, msgs)
				for i := range slots {
					linuxSegPool.Put(slots[i])
					msgs[i].Buffers = nil
				}
			}
		}
	}
	msgs := make([]ipv4.Message, 0, linuxSendBatch)
	slots := make([]*[]byte, 0, linuxSendBatch)
	addrs := make([]net.IPAddr, 0, linuxSendBatch)
	for {
		select {
		case <-t.done:
			return
		case first := <-t.outq:
			msgs = msgs[:0]
			slots = slots[:0]
			addrs = addrs[:0]
			{
				var a [4]byte
				copy(a[:], first.dst[:4])
				addrs = append(addrs, net.IPAddr{IP: a[:]})
				msgs = append(msgs, ipv4.Message{Buffers: [][]byte{first.data}, Addr: &addrs[len(addrs)-1]})
				slots = append(slots, first.slot)
			}
		drain4:
			for len(msgs) < linuxSendBatch {
				select {
				case s := <-t.outq:
					var a [4]byte
					copy(a[:], s.dst[:4])
					addrs = append(addrs, net.IPAddr{IP: a[:]})
					msgs = append(msgs, ipv4.Message{Buffers: [][]byte{s.data}, Addr: &addrs[len(addrs)-1]})
					slots = append(slots, s.slot)
				default:
					break drain4
				}
			}
			sendAll4(t.batch4, msgs)
			for i := range slots {
				linuxSegPool.Put(slots[i])
				msgs[i].Buffers = nil
			}
		}
	}
}

// recvBatch reads one recvmmsg batch and invokes handle for every TCP segment.
// For IPv4 raw sockets x/net ReadBatch retains the IPv4 header (unlike
// ReadFromIP), so the header is stripped here before handing the TCP segment to
// the same parser used by the single-packet path.
func (t *linuxTransport) recvBatch(handle func([]byte, netip.Addr)) error {
	if t.isV6 {
		for i := range t.rx6 {
			t.rx6[i].N = 0
			t.rx6[i].Addr = nil
		}
		n, err := t.batch6.ReadBatch(t.rx6, 0)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			m := &t.rx6[i]
			if m.N <= 0 {
				continue
			}
			src, ok := rawAddrIP(m.Addr, true)
			if !ok {
				continue
			}
			handle(m.Buffers[0][:m.N], src)
		}
		return nil
	}
	for i := range t.rx4 {
		t.rx4[i].N = 0
		t.rx4[i].Addr = nil
	}
	n, err := t.batch4.ReadBatch(t.rx4, 0)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		m := &t.rx4[i]
		if m.N <= 0 {
			continue
		}
		b := m.Buffers[0][:m.N]
		if len(b) < 20 || b[0]>>4 != 4 {
			continue
		}
		ihl := int(b[0]&0x0f) * 4
		if ihl < 20 || ihl > len(b) {
			continue
		}
		src, ok := rawAddrIP(m.Addr, false)
		if !ok {
			continue
		}
		handle(b[ihl:], src)
	}
	return nil
}

// rawAddrIP converts the source address returned by x/net ReadBatch.
func rawAddrIP(a net.Addr, v6 bool) (netip.Addr, bool) {
	var ip net.IP
	switch x := a.(type) {
	case *net.IPAddr:
		if x != nil {
			ip = x.IP
		}
	case *net.TCPAddr:
		if x != nil {
			ip = x.IP
		}
	case *net.UDPAddr:
		if x != nil {
			ip = x.IP
		}
	}
	if v6 {
		ip16 := ip.To16()
		if ip16 == nil || len(ip) == net.IPv4len {
			return netip.Addr{}, false
		}
		var b [16]byte
		copy(b[:], ip16)
		return netip.AddrFrom16(b), true
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return netip.Addr{}, false
	}
	var b [4]byte
	copy(b[:], ip4)
	return netip.AddrFrom4(b), true
}

func (t *linuxTransport) recvSeg(buf []byte) (int, netip.Addr, error) {
	n, addr, err := t.conn.ReadFromIP(buf)
	if err != nil {
		return 0, netip.Addr{}, err
	}
	if t.isV6 {
		ip16 := addr.IP.To16()
		if ip16 == nil || len(addr.IP) != net.IPv6len {
			return 0, netip.Addr{}, errors.New("faketcp: raw read from a non-IPv6 source")
		}
		var b [16]byte
		copy(b[:], ip16)
		return n, netip.AddrFrom16(b), nil
	}
	ip4 := addr.IP.To4()
	if ip4 == nil {
		return 0, netip.Addr{}, errors.New("faketcp: raw read from a non-IPv4 source")
	}
	var b [4]byte
	copy(b[:], ip4)
	return n, netip.AddrFrom4(b), nil
}

// sendAll4 retries partial sendmmsg results and transient EAGAIN/ENOBUFS.
// x/net returns the number actually sent; anything left is retried briefly and
// then dropped as packet loss (KCP/FEC recover it).
func sendAll4(pc *ipv4.PacketConn, msgs []ipv4.Message) {
	start, attempts := 0, 0
	for start < len(msgs) {
		n, err := pc.WriteBatch(msgs[start:], 0)
		if n > 0 {
			start += n
			attempts = 0
		}
		if start >= len(msgs) {
			return
		}
		if err == nil && n == 0 {
			return
		}
		if err != nil && !isTransientSendError(err) && n == 0 {
			return
		}
		attempts++
		if attempts >= 16 {
			return
		}
		time.Sleep(50 * time.Microsecond)
	}
}

func sendAll6(pc *ipv6.PacketConn, msgs []ipv6.Message) {
	start, attempts := 0, 0
	for start < len(msgs) {
		n, err := pc.WriteBatch(msgs[start:], 0)
		if n > 0 {
			start += n
			attempts = 0
		}
		if start >= len(msgs) {
			return
		}
		if err == nil && n == 0 {
			return
		}
		if err != nil && !isTransientSendError(err) && n == 0 {
			return
		}
		attempts++
		if attempts >= 16 {
			return
		}
		time.Sleep(50 * time.Microsecond)
	}
}

func (t *linuxTransport) close() error {
	t.closeOne.Do(func() { close(t.done) })
	return t.conn.Close()
}
