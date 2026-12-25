// Package faketcp carries datagrams inside TCP segments that are sent and
// received without the operating system's TCP stack (raw IP socket on Linux,
// WinDivert on Windows). It does not retransmit, reorder or acknowledge
// reliably: every WriteTo emits exactly one segment, every received segment is
// delivered once. Reliability belongs to the layer above (KCP).
//
// PacketConn implements net.PacketConn so kcp-go can use it directly
// (NewConn2 / NewConn4 on the client, ServeConn on the server).
package faketcp

import (
	"container/list"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	roleClient = 1
	roleServer = 2

	handshakeRetries  = 5
	handshakeInterval = time.Second
	inboxSize         = 8192 // buffered inbound datagrams per PacketConn (was 1024)
	defaultWindow     = 65535
	// pacedOverhead is the approximate IP+TCP header size charged on top of
	// the payload when a send rate is configured (IPv4 20+20; IPv6 adds 20).
	pacedOverhead = 40
	// pacerQueueSize bounds the asynchronous send queue used when pacing is
	// enabled. It is large enough to absorb a full KCP window burst without
	// blocking kcp-go's post-processing goroutine.
	pacerQueueSize = 4096
)

// MaxPeers is the default upper bound on how many remote endpoints a listener
// tracks at once.
const MaxPeers = 1024

// HalfOpenTimeout is how long a peer may stay half-open (SYN answered with
// SYN|ACK, but no authenticated payload received yet) before it is swept.
// The lifetime is measured from the SYN that created the state and is never
// extended by retransmitted or ignored SYNs.
const HalfOpenTimeout = 6 * time.Second

// PeerIdleTimeout is how long an established peer may stay silent before its
// state is dropped.
const PeerIdleTimeout = 60 * time.Second

// SynAuth is the stateless SYN pre-authentication hook. When configured, a
// SYN is only answered (and only allocates state) if VerifyISN accepts the
// client's initial sequence number. The server keeps no state for rejects.
type SynAuth interface {
	// MakeISN returns a SYN sequence number valid around now.
	MakeISN(now time.Time) uint32
	// VerifyISN reports whether isn is an acceptable SYN sequence number now.
	VerifyISN(isn uint32, now time.Time) bool
}

// Options configures a PacketConn.
type Options struct {
	// SynAuth enables stateless SYN pre-authentication (server side) and
	// generation of authenticated SYN sequence numbers (client side).
	SynAuth SynAuth
	// VerifyPayload, when non-nil, is consulted for payload segments coming
	// from a half-open peer. The peer only becomes established after one
	// payload passes this check (e.g. AEAD authentication); unauthenticated
	// payloads are dropped and the peer stays half-open. When nil any
	// payload establishes the peer (unauthenticated transport mode, tests).
	VerifyPayload func(payload []byte) bool
	// ReplayProtection enables the bounded duplicate-payload cache. Only
	// meaningful together with AEAD (see replay.go).
	ReplayProtection bool
	// MaxPeers overrides MaxPeers when > 0.
	MaxPeers int
	// HalfOpenTimeout overrides HalfOpenTimeout when > 0.
	HalfOpenTimeout time.Duration
	// PeerIdleTimeout overrides PeerIdleTimeout when > 0.
	PeerIdleTimeout time.Duration
	// SendLimiter, when non-nil, paces every outgoing data segment through
	// this shared token bucket. All PacketConns given the same limiter share
	// one rate budget (the client uses this for all sessions of the client).
	SendLimiter *RateLimiter
	// SendLimiterFor, when non-nil, selects the shared token bucket for a
	// destination address (the server uses this to share one bucket across
	// all sessions belonging to the same client).
	SendLimiterFor func(addr net.Addr) *RateLimiter
}

var (
	// ErrNoPeer is returned by WriteTo for an address that has no handshake state.
	ErrNoPeer = errors.New("faketcp: no peer state for address")
	// ErrNotSupported is returned by operations a platform backend lacks.
	ErrNotSupported = errors.New("faketcp: not supported on this platform")
)

// transport is the OS-specific packet I/O backend.
type transport interface {
	// sendSeg transmits one TCP segment to dst. srcPort is always the local
	// fake port. Implementations add the checksum. Not called concurrently.
	sendSeg(dst netip.AddrPort, srcPort, dstPort uint16, seq, ack uint32, flags byte, payload []byte) error
	// recvSeg blocks until the next TCP segment addressed to the local port
	// arrives, copies the TCP segment (no IP header) into buf and returns its
	// length plus the sender's IP. close() must unblock it with an error.
	recvSeg(buf []byte) (n int, src netip.Addr, err error)
	// close releases OS resources and unblocks a pending recvSeg.
	close() error
}

// batchTransport is an optional transport extension that receives several TCP
// segments per syscall (recvmmsg on Linux). readLoop falls back to recvSeg when
// the backend does not implement it.
type batchTransport interface {
	recvBatch(handle func([]byte, netip.Addr)) error
}

// peer is the fake TCP state of one remote endpoint. All fields are guarded by PacketConn.mu.
type peer struct {
	raddr           netip.AddrPort
	iss             uint32 // our initial sequence number
	sndNxt          uint32 // next sequence number we will put on the wire
	rcvNxt          uint32 // next sequence number we expect from the peer (sent as ack)
	lastSeen        time.Time
	createdAt       time.Time     // when the current SYN created/reset the state
	established     bool          // true only after an authenticated payload was received
	halfElem        *list.Element // element in PacketConn.halfOpen while !established
	rxExpectedBytes uint64        // highest wire-sequence extent reached (received + currently missing)
	rxDataBytes     uint64        // payload bytes actually received after establishment
}

type datagram struct {
	from    netip.AddrPort
	payload []byte
	slot    *[]byte // pooled backing buffer, recycled by ReadFrom
}

// inboxPool removes the per-packet heap allocation on the receive path.
// Packets are copied into a pooled 1600-byte slice, queued to the inbox, and
// returned to the pool once kcp-go's ReadFrom has copied the payload out.
var inboxPool = sync.Pool{New: func() any {
	b := make([]byte, 1600)
	return &b
}}

// pacedSegment is one encrypted KCP datagram waiting for its paced wire slot.
type pacedSegment struct {
	addr     netip.AddrPort
	data     []byte
	enqueued time.Time // diagnostic: time entered pqueue
}

// Stats are cumulative counters. They are read with Stats().
type Stats struct {
	rxSegments  atomic.Uint64
	rxBytes     atomic.Uint64
	txSegments  atomic.Uint64
	txBytes     atomic.Uint64
	rxDropped   atomic.Uint64 // inbox full
	rxBad       atomic.Uint64 // malformed header
	rxRST       atomic.Uint64 // RST from a real kernel or a middlebox; ignored
	txErrors    atomic.Uint64
	synOK       atomic.Uint64
	synRejected atomic.Uint64 // MaxPeers reached and nothing evictable
	synAuthFail atomic.Uint64 // SYN rejected by stateless pre-auth (no state, no reply)
	synEvicted  atomic.Uint64 // half-open peers evicted to admit a new SYN
	rxBadAuth   atomic.Uint64 // payload from a half-open peer failed VerifyPayload
	rxReplay    atomic.Uint64 // duplicate payload dropped by the replay cache

	// Diagnostic pacing-queue counters (one pqueue per PacketConn; on the
	// server listener that means one queue shared by every session).
	pqueueMaxDepth     atomic.Uint64
	pqueueFullBlocks   atomic.Uint64
	pqueueBlockNanos   atomic.Uint64
	pqueueWaitNanos    atomic.Uint64
	pqueueWaitCalls    atomic.Uint64
	pqueueMaxWaitNanos atomic.Uint64
	pqueueDrops        atomic.Uint64 // currently always 0: pqueue blocks when full
}

// StatsSnapshot is a plain-value copy of the counters for logging.
type StatsSnapshot struct {
	Peers              int
	RxSegments         uint64
	RxBytes            uint64
	TxSegments         uint64
	TxBytes            uint64
	RxDropped          uint64
	RxBad              uint64
	RxRST              uint64
	TxErrors           uint64
	SynOK              uint64
	SynRejected        uint64
	SynAuthFail        uint64
	SynEvicted         uint64
	RxBadAuth          uint64
	RxReplay           uint64
	PqueueCapacity     int
	PqueueMaxDepth     uint64
	PqueueFullBlocks   uint64
	PqueueBlockNanos   uint64
	PqueueWaitNanos    uint64
	PqueueWaitCalls    uint64
	PqueueMaxWaitNanos uint64
	PqueueDrops        uint64
}

// PacketConn is a fake TCP endpoint that implements net.PacketConn.
type PacketConn struct {
	tr     transport
	role   int
	local  *net.UDPAddr
	isn    uint32 // client: our initial sequence number
	remote netip.AddrPort
	hsCh   chan uint32 // client: server ISNs from SYN|ACK, filled by readLoop

	mu     sync.Mutex // guards peers, closed; also serialises sends so seq order == wire order
	peers  map[netip.AddrPort]*peer
	closed bool

	// limiterMu guards limiter/limiterFor. limiter is a shared token bucket
	// supplied via Options.SendLimiter or created by SetSendRate; limiterFor
	// selects a per-destination bucket on a shared listener PacketConn.
	limiterMu  sync.RWMutex
	limiter    *RateLimiter
	limiterFor func(net.Addr) *RateLimiter

	// Asynchronous pacing (enabled when a limiter is configured). WriteTo
	// copies the payload into pqueue and returns immediately so the caller
	// (kcp-go's postProcess goroutine) never blocks on the rate schedule;
	// pacerLoop charges the shared bucket and performs the raw-socket sends.
	// This keeps kcp-go's fixed-size output channel from overflowing and
	// dropping segments under a configured rate.
	pacerOnce sync.Once
	pqueue    chan pacedSegment

	// Handshake / resource hygiene (set at construction, immutable afterwards).
	maxPeers        int
	halfOpenTimeout time.Duration
	peerIdleTimeout time.Duration
	halfOpen        *list.List // *peer entries in createdAt order (oldest at front)
	synAuth         SynAuth
	verifyPayload   func([]byte) bool
	replay          *replayCache // nil = disabled; used only from readLoop

	in   chan datagram
	done chan struct{}
	once sync.Once

	termMu sync.Mutex
	term   error

	dmu       sync.Mutex
	rdl       time.Time
	wdl       time.Time
	rdlNotify chan struct{}

	stats Stats
}

func newPacketConn(role int, tr transport, local *net.UDPAddr, remote netip.AddrPort, isn uint32, opts Options) *PacketConn {
	c := &PacketConn{
		tr:              tr,
		role:            role,
		local:           local,
		remote:          remote,
		isn:             isn,
		peers:           make(map[netip.AddrPort]*peer),
		halfOpen:        list.New(),
		maxPeers:        MaxPeers,
		halfOpenTimeout: HalfOpenTimeout,
		peerIdleTimeout: PeerIdleTimeout,
		synAuth:         opts.SynAuth,
		verifyPayload:   opts.VerifyPayload,
		in:              make(chan datagram, inboxSize),
		done:            make(chan struct{}),
		rdlNotify:       make(chan struct{}),
		limiter:         opts.SendLimiter,
		limiterFor:      opts.SendLimiterFor,
	}
	if opts.SendLimiterFor != nil {
		// Resolve it once at construction so pacing always checks the live map.
		c.limiterFor = opts.SendLimiterFor
	}
	if c.limiter != nil || c.limiterFor != nil {
		c.ensurePacer()
	}
	if opts.MaxPeers > 0 {
		c.maxPeers = opts.MaxPeers
	}
	if opts.HalfOpenTimeout > 0 {
		c.halfOpenTimeout = opts.HalfOpenTimeout
	}
	if opts.PeerIdleTimeout > 0 {
		c.peerIdleTimeout = opts.PeerIdleTimeout
	}
	if opts.ReplayProtection {
		c.replay = newReplayCache(replayWindowSize)
	}
	if role == roleClient {
		c.hsCh = make(chan uint32, 4)
	}
	go c.readLoop()
	return c
}

// listen opens a listening fake TCP endpoint on ip:port. The server must pass the
// address that is actually configured on its NIC (never 0.0.0.0 / ::).
// Both IPv4 and IPv6 addresses are supported.
func listen(ip netip.Addr, port int, opts Options) (*PacketConn, error) {
	if !ip.IsValid() || ip.Is4In6() {
		return nil, errors.New("faketcp: Listen requires an IPv4 or IPv6 address")
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("faketcp: invalid port %d", port)
	}
	tr, err := newListenTransport(ip, uint16(port))
	if err != nil {
		return nil, err
	}
	local := &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port}
	c := newPacketConn(roleServer, tr, local, netip.AddrPort{}, 0, opts)
	go c.sweepLoop()
	return c, nil
}

// Dial performs the fake TCP handshake with server and returns a ready
// PacketConn. It is equivalent to DialWithOptions(server, Options{}): the SYN
// carries a random sequence number and no payload verification is installed.
func Dial(server *net.UDPAddr) (*PacketConn, error) {
	return DialWithOptions(server, Options{})
}

// DialWithOptions is Dial with pre-authenticated SYN generation (Options.SynAuth),
// payload verification and replay protection.
func DialWithOptions(server *net.UDPAddr, opts Options) (*PacketConn, error) {
	if server == nil || server.IP == nil {
		return nil, errors.New("faketcp: nil server address")
	}
	if server.Port <= 0 || server.Port > 65535 {
		return nil, fmt.Errorf("faketcp: invalid server port %d", server.Port)
	}
	var remote netip.AddrPort
	if sip4 := server.IP.To4(); sip4 != nil {
		var s4 [4]byte
		copy(s4[:], sip4)
		remote = netip.AddrPortFrom(netip.AddrFrom4(s4), uint16(server.Port))
	} else if sip16 := server.IP.To16(); sip16 != nil {
		var s16 [16]byte
		copy(s16[:], sip16)
		remote = netip.AddrPortFrom(netip.AddrFrom16(s16), uint16(server.Port))
	} else {
		return nil, errors.New("faketcp: invalid server IP address")
	}

	localIP, err := localIPFor(remote)
	if err != nil {
		return nil, fmt.Errorf("faketcp: determine local IP for %s: %w", remote, err)
	}
	port, err := pickSourcePort(remote.Addr().Is6())
	if err != nil {
		return nil, fmt.Errorf("faketcp: pick local port: %w", err)
	}
	if localIP.Is6() != remote.Addr().Is6() {
		return nil, fmt.Errorf("faketcp: local address %s and server %s are different address families", localIP, remote.Addr())
	}
	local := &net.UDPAddr{IP: net.IP(localIP.AsSlice()), Port: port}

	tr, err := newDialTransport(netip.AddrPortFrom(localIP, uint16(port)), remote)
	if err != nil {
		return nil, err
	}

	isn := randomUint32()
	if opts.SynAuth != nil {
		isn = opts.SynAuth.MakeISN(time.Now())
	}
	c := newPacketConn(roleClient, tr, local, remote, isn, opts)

	var peerISN uint32
	ok := false
	for try := 0; try < handshakeRetries && !ok; try++ {
		if err := c.tr.sendSeg(remote, uint16(port), remote.Port(), isn, 0, flagSYN, nil); err != nil {
			c.terminate(fmt.Errorf("send SYN: %w", err))
			return nil, fmt.Errorf("faketcp: send SYN to %s: %w", remote, err)
		}
		timer := time.NewTimer(handshakeInterval)
	wait:
		for {
			select {
			case s := <-c.hsCh:
				peerISN = s
				ok = true
				timer.Stop()
				break wait
			case <-timer.C:
				break wait
			case <-c.done:
				timer.Stop()
				return nil, fmt.Errorf("faketcp: handshake with %s aborted: %w", remote, c.termination())
			}
		}
	}
	if !ok {
		c.terminate(errors.New("handshake timeout"))
		return nil, fmt.Errorf("faketcp: handshake with %s timed out (%d SYN attempts, no SYN|ACK)", remote, handshakeRetries)
	}

	p := &peer{raddr: remote, iss: peerISN, sndNxt: isn + 1, rcvNxt: peerISN + 1, lastSeen: time.Now()}
	c.mu.Lock()
	c.peers[remote] = p
	err = c.sendPeerLocked(p, flagACK, nil)
	c.mu.Unlock()
	if err != nil {
		c.terminate(err)
		return nil, fmt.Errorf("faketcp: send ACK to %s: %w", remote, err)
	}
	return c, nil
}

func (c *PacketConn) readLoop() {
	if bt, ok := c.tr.(batchTransport); ok {
		handle := func(b []byte, src netip.Addr) { c.handleSegment(b, src) }
		for {
			if err := bt.recvBatch(handle); err != nil {
				c.terminate(err)
				return
			}
		}
	}
	buf := make([]byte, 65535)
	for {
		n, src, err := c.tr.recvSeg(buf)
		if err != nil {
			c.terminate(err)
			return
		}
		c.handleSegment(buf[:n], src)
	}
}

func (c *PacketConn) handleSegment(b []byte, src netip.Addr) {
	h, err := parseSegment(b)
	if err != nil {
		c.stats.rxBad.Add(1)
		return
	}
	if h.dstPort != uint16(c.local.Port) {
		return // the OS filter should already drop these
	}
	from := netip.AddrPortFrom(src, h.srcPort)
	payload := b[h.off:]
	c.stats.rxSegments.Add(1)

	if h.flags&flagRST != 0 {
		// We never send RST and never expect one. A RST reaching us was made
		// by a real kernel or injected by a middlebox; the fake layer ignores
		// it so that a stray RST cannot kill the tunnel.
		c.stats.rxRST.Add(1)
		return
	}

	switch c.role {
	case roleClient:
		if from != c.remote {
			return
		}
		if h.flags&flagSYN != 0 {
			if h.flags&flagACK != 0 && h.ack == c.isn+1 {
				select {
				case c.hsCh <- h.seq:
				default:
				}
			}
			return
		}
	case roleServer:
		if h.flags&flagSYN != 0 && h.flags&flagACK == 0 {
			c.handleSyn(h, from)
			return
		}
	}

	now := time.Now()
	c.mu.Lock()
	p := c.peers[from]
	if p == nil {
		c.mu.Unlock()
		return // no handshake state for this flow
	}
	if !p.established {
		// A half-open peer only becomes established after an authenticated
		// payload (VerifyPayload, e.g. AEAD open). Invalid payloads are
		// dropped without touching lastSeen; the peer stays half-open and
		// subject to the short half-open timeout / eviction.
		if len(payload) == 0 {
			c.mu.Unlock()
			return // pure ACK carries nothing to authenticate
		}
		if c.verifyPayload != nil && !c.verifyPayload(payload) {
			c.stats.rxBadAuth.Add(1)
			c.mu.Unlock()
			return
		}
		p.established = true
		c.removeHalfOpenLocked(p)
	}
	p.lastSeen = now
	if len(payload) > 0 {
		// Track how much sequence space has been covered versus how many
		// payload bytes actually arrived. Missing bytes are derived on demand
		// as rxExpectedBytes-rxDataBytes rather than accumulated permanently
		// when a gap is first seen: an out-of-order segment that arrives later
		// fills its hole, so reordering does not look like packet loss. Only
		// bytes that stay missing are real loss for adaptive FEC.
		p.rxDataBytes += uint64(len(payload))
		if end := h.seq + uint32(len(payload)); seqAfter(end, p.rcvNxt) {
			if adv := end - p.rcvNxt; adv > 0 && adv < 1<<22 {
				p.rxExpectedBytes += uint64(adv)
			}
			p.rcvNxt = end
		}
	}
	c.mu.Unlock()

	if len(payload) == 0 {
		return // pure ACK
	}
	slotp := inboxPool.Get().(*[]byte)
	buf := *slotp
	if cap(buf) < len(payload) {
		buf = make([]byte, len(payload))
		slotp = &buf
	}
	cp := buf[:len(payload)]
	copy(cp, payload)
	if c.replay != nil && c.replay.observed(cp) {
		c.stats.rxReplay.Add(1) // bounded-window duplicate mitigation, see replay.go
		inboxPool.Put(slotp)
		return
	}
	c.stats.rxBytes.Add(uint64(len(payload)))
	select {
	case c.in <- datagram{from: from, payload: cp, slot: slotp}:
	default:
		inboxPool.Put(slotp)
		c.stats.rxDropped.Add(1) // inbox full: drop, KCP will retransmit
	}
}

// PeerWireStats returns the current number of sequence-space bytes still
// missing for addr and the cumulative payload bytes received. Callers can
// sample both values over an interval to estimate raw FakeTCP path loss
// without permanently counting packets that were merely reordered. ok is
// false when no peer exists.
func (c *PacketConn) PeerWireStats(addr net.Addr) (gapBytes, dataBytes uint64, ok bool) {
	ap, err := addrPortOf(addr)
	if err != nil {
		return 0, 0, false
	}
	c.mu.Lock()
	p := c.peers[ap]
	if p == nil {
		c.mu.Unlock()
		return 0, 0, false
	}
	var missing uint64
	if p.rxExpectedBytes > p.rxDataBytes {
		missing = p.rxExpectedBytes - p.rxDataBytes
	}
	data := p.rxDataBytes
	c.mu.Unlock()
	return missing, data, true
}

// PeerGapRatio returns the fraction of sequence-space bytes that are still
// missing for addr (missing / (received + missing)). It is used by the
// adaptive FEC controller and is only meaningful once a peer has received
// some traffic; 0 is returned before that.
func (c *PacketConn) PeerGapRatio(addr net.Addr) float64 {
	missing, data, ok := c.PeerWireStats(addr)
	if !ok {
		return 0
	}
	total := missing + data
	if total == 0 {
		return 0
	}
	return float64(missing) / float64(total)
}

// handleSyn answers a client SYN with SYN|ACK and creates (or resets) the peer state.
// Called from readLoop with no locks held.
func (c *PacketConn) handleSyn(h segmentHeader, from netip.AddrPort) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.synAuth != nil && !c.synAuth.VerifyISN(h.seq, now) {
		// Stateless pre-auth failure: no state is allocated, nothing is sent.
		c.stats.synAuthFail.Add(1)
		return
	}
	p := c.peers[from]
	switch {
	case p == nil:
		if len(c.peers) >= c.maxPeers && !c.evictHalfOpenLocked() {
			c.stats.synRejected.Add(1)
			return
		}
		p = c.newPeerLocked(from, h.seq, now)
		c.peers[from] = p
		c.stats.synOK.Add(1)
	case !p.established && p.rcvNxt == h.seq+1:
		// Retransmitted SYN for the handshake we already answered: resend
		// SYN|ACK with the same ISN. createdAt is NOT refreshed, so a
		// retransmitted SYN cannot keep a half-open peer alive.
	default:
		// Same 4-tuple, new (already authenticated) SYN. Either the peer was
		// half-open with a different ISN, or it was established: the client
		// restarted and reused the same source port, or a captured SYN was
		// replayed inside the syn-auth time window.
		//
		// Reset the sequence state to half-open and answer immediately so a
		// restarted client is not blocked. FakeTCP delivers payloads without
		// requiring sequence agreement, so an existing KCP session is not
		// broken by this reset.
		c.removeHalfOpenLocked(p)
		*p = peer{raddr: from, iss: randomUint32(), rcvNxt: h.seq + 1, lastSeen: now, createdAt: now}
		p.sndNxt = p.iss
		p.halfElem = c.halfOpen.PushBack(p)
		c.stats.synOK.Add(1)
	}
	// sendPeerLocked records txErrors itself.
	_ = c.sendPeerLocked(p, flagSYN|flagACK, nil)
}

// newPeerLocked creates a half-open peer and appends it to the FIFO. c.mu must be held.
func (c *PacketConn) newPeerLocked(from netip.AddrPort, clientSeq uint32, now time.Time) *peer {
	p := &peer{raddr: from, iss: randomUint32(), rcvNxt: clientSeq + 1, lastSeen: now, createdAt: now}
	p.sndNxt = p.iss
	p.halfElem = c.halfOpen.PushBack(p)
	return p
}

// removeHalfOpenLocked detaches p from the half-open FIFO if it is on it.
func (c *PacketConn) removeHalfOpenLocked(p *peer) {
	if p.halfElem != nil {
		c.halfOpen.Remove(p.halfElem)
		p.halfElem = nil
	}
}

// evictHalfOpenLocked drops the oldest half-open peer to make room for a new
// SYN. Established peers are never evicted. c.mu must be held.
func (c *PacketConn) evictHalfOpenLocked() bool {
	front := c.halfOpen.Front()
	if front == nil {
		return false
	}
	p := front.Value.(*peer)
	c.halfOpen.Remove(front)
	p.halfElem = nil
	delete(c.peers, p.raddr)
	c.stats.synEvicted.Add(1)
	return true
}

// sendPeerLocked builds and sends one segment for p. c.mu must be held.
func (c *PacketConn) sendPeerLocked(p *peer, flags byte, payload []byte) error {
	seq := p.sndNxt
	if flags&flagSYN != 0 {
		seq = p.iss
	}
	// Raw IP sockets can transiently fail with ENOBUFS/EAGAIN when a burst
	// fills the kernel send buffer (for example, a 32 KiB TLS write split into
	// ~28 KCP segments). FakeTCP is explicitly an unreliable datagram layer:
	// retry a few times, then treat the segment as lost so KCP retransmits or
	// FEC recovers it. Returning the error to kcp-go would make it treat this
	// as a fatal socket error and surface a partial write to smux/TLS, which
	// corrupts framing.
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		err = c.tr.sendSeg(p.raddr, uint16(c.local.Port), p.raddr.Port(), seq, p.rcvNxt, flags, payload)
		if err == nil || !isTransientSendError(err) {
			break
		}
		if attempt < 7 {
			// Let the kernel/qdisc drain a slot instead of dropping bursts
			// (which would cause a retransmission storm under FEC/window load).
			time.Sleep(50 * time.Microsecond)
		}
	}
	if err != nil {
		c.stats.txErrors.Add(1)
		if flags&flagPSH != 0 && isTransientSendError(err) {
			// Drop as packet loss on the lossy path; keep sequence spaces
			// moving because FakeTCP does not use seq for retransmission.
			if flags&flagSYN != 0 {
				p.sndNxt = p.iss + 1
			} else {
				p.sndNxt += uint32(len(payload))
			}
			p.lastSeen = time.Now()
			return nil
		}
		return err // sequence numbers do not advance on a failed send
	}
	if flags&flagSYN != 0 {
		p.sndNxt = p.iss + 1
	} else {
		p.sndNxt += uint32(len(payload))
	}
	p.lastSeen = time.Now()
	c.stats.txSegments.Add(1)
	c.stats.txBytes.Add(uint64(len(payload)))
	return nil
}

func (c *PacketConn) sweepLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			c.sweepOnce(now)
		}
	}
}

// sweepOnce drops half-open peers older than halfOpenTimeout (the FIFO is
// ordered by createdAt, so expired entries sit at the front) and established
// peers that have been silent for longer than peerIdleTimeout.
func (c *PacketConn) sweepOnce(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for front := c.halfOpen.Front(); front != nil; {
		next := front.Next()
		p := front.Value.(*peer)
		if now.Sub(p.createdAt) <= c.halfOpenTimeout {
			break
		}
		c.halfOpen.Remove(front)
		p.halfElem = nil
		delete(c.peers, p.raddr)
		front = next
	}
	for k, p := range c.peers {
		if p.established && now.Sub(p.lastSeen) > c.peerIdleTimeout {
			delete(c.peers, k)
		}
	}
}

// SetSendRate limits outgoing FakeTCP data segments to bytesPerSec wire
// bytes per second using a private shared token bucket (burst at most 5 ms).
// Each segment is charged len(payload)+40/60 bytes (IPv4/IPv6 wire size).
// 0 disables the private limit. Handshake segments (SYN, SYN|ACK) are never
// paced. When a SendLimiter/SendLimiterFor bucket was supplied via Options,
// it takes precedence for limiting; SetSendRate only adds/removes the
// PacketConn's own bucket.
func (c *PacketConn) SetSendRate(bytesPerSec int64) {
	c.limiterMu.Lock()
	if bytesPerSec <= 0 {
		c.limiter = nil
	} else {
		c.limiter = NewRateLimiter(bytesPerSec)
	}
	c.limiterMu.Unlock()
	if bytesPerSec > 0 {
		c.ensurePacer()
	}
}

// ensurePacer starts the asynchronous pacing queue once.
func (c *PacketConn) ensurePacer() {
	c.pacerOnce.Do(func() {
		size := pacerQueueSize
		if v := os.Getenv("XU_TEST_PQUEUE_SIZE"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				size = n
			}
		}
		c.pqueue = make(chan pacedSegment, size)
		go c.pacerLoop()
	})
}

func (c *PacketConn) notePqueueDepth() {
	d := uint64(len(c.pqueue))
	for {
		old := c.stats.pqueueMaxDepth.Load()
		if d <= old || c.stats.pqueueMaxDepth.CompareAndSwap(old, d) {
			return
		}
	}
}

// pacingEnabled reports whether WriteTo must enqueue instead of sending
// synchronously.
func (c *PacketConn) pacingEnabled() bool {
	c.limiterMu.RLock()
	enabled := c.limiter != nil || c.limiterFor != nil
	c.limiterMu.RUnlock()
	return enabled
}

// limiterForSeg returns the shared token bucket that governs a segment to ap.
func (c *PacketConn) limiterForSeg(ap netip.AddrPort) *RateLimiter {
	c.limiterMu.RLock()
	defer c.limiterMu.RUnlock()
	if c.limiter != nil {
		return c.limiter
	}
	if c.limiterFor != nil {
		return c.limiterFor(udpAddr(ap))
	}
	return nil
}

// pacerLoop drains the asynchronous send queue, charging the shared token
// bucket before each actual raw-socket send.
func (c *PacketConn) pacerLoop() {
	for {
		select {
		case <-c.done:
			return
		case seg := <-c.pqueue:
			c.notePqueueDepth()
			if !seg.enqueued.IsZero() {
				w := time.Since(seg.enqueued)
				if w > 0 {
					ns := uint64(w)
					c.stats.pqueueWaitNanos.Add(ns)
					c.stats.pqueueWaitCalls.Add(1)
					noteMax(&c.stats.pqueueMaxWaitNanos, ns)
				}
			}
			if lim := c.limiterForSeg(seg.addr); lim != nil {
				overhead := 40 // IPv4 IP+TCP headers
				if seg.addr.Addr().Is6() {
					overhead = 60 // IPv6 IP+TCP headers
				}
				lim.Wait(len(seg.data) + overhead)
			}
			c.sendPaced(seg)
		}
	}
}

// sendPaced performs the raw send for one paced datagram. Errors are counted
// and otherwise ignored: a paced datagram has left kcp-go's hands and KCP
// will retransmit it if it never arrives.
func (c *PacketConn) sendPaced(seg pacedSegment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if err := c.writeExpired(); err != nil {
		return
	}
	p := c.peers[seg.addr]
	if p == nil {
		return
	}
	_ = c.sendPeerLocked(p, flagPSH|flagACK, seg.data)
}

// WriteTo sends p as exactly one fake TCP segment (PSH|ACK) to addr.
// It never retransmits. With no send rate configured it transmits
// synchronously. With a send rate configured it copies p into the bounded
// pacing queue and returns as soon as the copy is queued (blocking only when
// the queue is full), so kcp-go's output channel is not held up by the rate
// schedule.
func (c *PacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > MaxPayload {
		return 0, fmt.Errorf("faketcp: payload of %d bytes exceeds MaxPayload (%d)", len(p), MaxPayload)
	}
	ap, err := addrPortOf(addr)
	if err != nil {
		return 0, err
	}
	if c.pacingEnabled() {
		buf := make([]byte, len(p))
		copy(buf, p)
		seg := pacedSegment{addr: ap, data: buf, enqueued: time.Now()}
		select {
		case c.pqueue <- seg:
			c.notePqueueDepth()
			return len(p), nil
		default:
			// Queue full: block (do not drop) and record how long backpressure
			// was applied so benchmarks can tell whether 4096 is a bottleneck.
			start := time.Now()
			select {
			case c.pqueue <- seg:
				c.stats.pqueueFullBlocks.Add(1)
				c.stats.pqueueBlockNanos.Add(uint64(time.Since(start)))
				c.notePqueueDepth()
				return len(p), nil
			case <-c.done:
				return 0, net.ErrClosed
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if err := c.writeExpired(); err != nil {
		return 0, err
	}
	p2 := c.peers[ap]
	if p2 == nil {
		return 0, ErrNoPeer
	}
	if err := c.sendPeerLocked(p2, flagPSH|flagACK, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// ReadFrom returns the payload of the next data segment, with addr set to the
// sender's *net.UDPAddr. It honours SetReadDeadline; on timeout it returns an
// error wrapping os.ErrDeadlineExceeded. After Close it returns net.ErrClosed.
func (c *PacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.dmu.Lock()
		dl := c.rdl
		notify := c.rdlNotify
		c.dmu.Unlock()

		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(d)
			timerC = timer.C
		}
		select {
		case d := <-c.in:
			stopTimer(timer)
			n := copy(p, d.payload)
			if d.slot != nil {
				inboxPool.Put(d.slot)
			}
			return n, udpAddr(d.from), nil
		case <-c.done:
			stopTimer(timer)
			return 0, nil, c.termination()
		case <-notify:
			stopTimer(timer)
			continue
		case <-timerC:
			return 0, nil, os.ErrDeadlineExceeded
		}
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// Close closes the endpoint. Pending and future ReadFrom calls return net.ErrClosed.
func (c *PacketConn) Close() error {
	c.terminate(net.ErrClosed)
	return nil
}

func (c *PacketConn) terminate(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		wasClosed := c.closed
		c.closed = true
		c.mu.Unlock()
		if wasClosed {
			err = net.ErrClosed
		}
		c.termMu.Lock()
		c.term = err
		c.termMu.Unlock()
		close(c.done)
		_ = c.tr.close()
	})
}

func (c *PacketConn) termination() error {
	c.termMu.Lock()
	err := c.term
	c.termMu.Unlock()
	if err == nil {
		return net.ErrClosed
	}
	return err
}

// LocalAddr returns the local fake endpoint as *net.UDPAddr.
func (c *PacketConn) LocalAddr() net.Addr { return c.local }

// SetDeadline sets both the read and the write deadline.
func (c *PacketConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

// SetReadDeadline sets the deadline for ReadFrom. A zero value disables it.
// A ReadFrom already blocked is woken up and re-evaluates the new deadline.
func (c *PacketConn) SetReadDeadline(t time.Time) error {
	c.dmu.Lock()
	c.rdl = t
	close(c.rdlNotify)
	c.rdlNotify = make(chan struct{})
	c.dmu.Unlock()
	return nil
}

// SetWriteDeadline sets the deadline for WriteTo. Writes never block; a write
// started after the deadline fails immediately with os.ErrDeadlineExceeded.
func (c *PacketConn) SetWriteDeadline(t time.Time) error {
	c.dmu.Lock()
	c.wdl = t
	c.dmu.Unlock()
	return nil
}

func (c *PacketConn) writeExpired() error {
	c.dmu.Lock()
	dl := c.wdl
	c.dmu.Unlock()
	if !dl.IsZero() && !time.Now().Before(dl) {
		return os.ErrDeadlineExceeded
	}
	return nil
}

// Stats returns a snapshot of the counters.
func (c *PacketConn) Stats() StatsSnapshot {
	c.mu.Lock()
	peers := len(c.peers)
	c.mu.Unlock()
	return StatsSnapshot{
		Peers:              peers,
		RxSegments:         c.stats.rxSegments.Load(),
		RxBytes:            c.stats.rxBytes.Load(),
		TxSegments:         c.stats.txSegments.Load(),
		TxBytes:            c.stats.txBytes.Load(),
		RxDropped:          c.stats.rxDropped.Load(),
		RxBad:              c.stats.rxBad.Load(),
		RxRST:              c.stats.rxRST.Load(),
		TxErrors:           c.stats.txErrors.Load(),
		SynOK:              c.stats.synOK.Load(),
		SynRejected:        c.stats.synRejected.Load(),
		SynAuthFail:        c.stats.synAuthFail.Load(),
		SynEvicted:         c.stats.synEvicted.Load(),
		RxBadAuth:          c.stats.rxBadAuth.Load(),
		RxReplay:           c.stats.rxReplay.Load(),
		PqueueCapacity:     cap(c.pqueue),
		PqueueMaxDepth:     c.stats.pqueueMaxDepth.Load(),
		PqueueFullBlocks:   c.stats.pqueueFullBlocks.Load(),
		PqueueBlockNanos:   c.stats.pqueueBlockNanos.Load(),
		PqueueWaitNanos:    c.stats.pqueueWaitNanos.Load(),
		PqueueWaitCalls:    c.stats.pqueueWaitCalls.Load(),
		PqueueMaxWaitNanos: c.stats.pqueueMaxWaitNanos.Load(),
		PqueueDrops:        c.stats.pqueueDrops.Load(),
	}
}

// seqAfter reports whether a is after b in 32-bit sequence space.
func seqAfter(a, b uint32) bool { return int32(a-b) > 0 }

func randomUint32() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("faketcp: crypto/rand failed: " + err.Error())
	}
	return binary.BigEndian.Uint32(b[:])
}

// localIPFor returns the local address the routing table would use to reach
// remote. No packet is sent (connect on UDP only does a route lookup).
func localIPFor(remote netip.AddrPort) (netip.Addr, error) {
	network := "udp4"
	if remote.Addr().Is6() {
		network = "udp6"
	}
	conn, err := net.DialUDP(network, nil, udpAddr(remote))
	if err != nil {
		return netip.Addr{}, err
	}
	defer conn.Close()
	la, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, errors.New("unexpected local address type")
	}
	ip, ok := netip.AddrFromSlice(la.IP)
	if !ok {
		return netip.Addr{}, errors.New("no local IP address")
	}
	return ip.Unmap(), nil
}

// pickSourcePort returns a free TCP port in 20000-29999. That range is below
// the default ephemeral ranges of both Linux (32768-60999) and Windows
// (49152-65535), so the OS will not hand the same port to a real socket while
// we use it as a fake TCP source port.
func pickSourcePort(v6 bool) (int, error) {
	network := "tcp4"
	var bindIP net.IP = net.IPv4zero
	if v6 {
		network = "tcp6"
		bindIP = net.IPv6zero
	}
	for i := 0; i < 32; i++ {
		port := 20000 + int(randomUint32()%10000)
		ln, err := net.ListenTCP(network, &net.TCPAddr{IP: bindIP, Port: port})
		if err != nil {
			continue // in use or excluded: try another
		}
		_ = ln.Close()
		return port, nil
	}
	return 0, errors.New("no free port in 20000-29999")
}

func addrPortOf(addr net.Addr) (netip.AddrPort, error) {
	ua, ok := addr.(*net.UDPAddr)
	if !ok || ua == nil {
		return netip.AddrPort{}, fmt.Errorf("faketcp: unsupported address type %T (want *net.UDPAddr)", addr)
	}
	a, ok := netip.AddrFromSlice(ua.IP)
	if !ok || ua.Port <= 0 || ua.Port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("faketcp: invalid IP address %v", addr)
	}
	return netip.AddrPortFrom(a.Unmap(), uint16(ua.Port)), nil
}

func udpAddr(ap netip.AddrPort) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IP(ap.Addr().AsSlice()), Port: int(ap.Port())}
}
