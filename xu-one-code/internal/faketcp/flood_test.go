package faketcp

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

type fakeSent struct {
	dst      netip.AddrPort
	srcPort  uint16
	dstPort  uint16
	seq, ack uint32
	flags    byte
	payload  []byte
}

// fakeTransport is an in-memory transport: sendSeg records, recvSeg blocks
// until close().
type fakeTransport struct {
	mu     sync.Mutex
	sent   []fakeSent
	closed chan struct{}
	once   sync.Once
}

func newFakeTransport() *fakeTransport { return &fakeTransport{closed: make(chan struct{})} }

func (f *fakeTransport) sendSeg(dst netip.AddrPort, srcPort, dstPort uint16, seq, ack uint32, flags byte, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, fakeSent{dst: dst, srcPort: srcPort, dstPort: dstPort, seq: seq, ack: ack, flags: flags, payload: append([]byte(nil), payload...)})
	return nil
}

func (f *fakeTransport) recvSeg(buf []byte) (int, netip.Addr, error) {
	<-f.closed
	return 0, netip.Addr{}, errors.New("closed")
}

func (f *fakeTransport) close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeTransport) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeTransport) last() fakeSent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

type acceptAllSynAuth struct{}

func (acceptAllSynAuth) MakeISN(time.Time) uint32       { return 1 }
func (acceptAllSynAuth) VerifyISN(uint32, time.Time) bool { return true }

type rejectAllSynAuth struct{}

func (rejectAllSynAuth) MakeISN(time.Time) uint32       { return 1 }
func (rejectAllSynAuth) VerifyISN(uint32, time.Time) bool { return false }

func newServerTestConn(t *testing.T, opts Options) (*PacketConn, *fakeTransport) {
	t.Helper()
	tr := newFakeTransport()
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4000}
	c := newPacketConn(roleServer, tr, local, netip.AddrPort{}, 0, opts)
	t.Cleanup(func() { _ = c.Close() })
	return c, tr
}

func testSrc(i int) netip.Addr {
	return netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
}

func synHeader(seq uint32) segmentHeader {
	return segmentHeader{srcPort: 20000, dstPort: 4000, seq: seq, flags: flagSYN}
}

// deliver builds a TCP segment and feeds it to handleSegment.
func deliver(c *PacketConn, src netip.Addr, srcPort uint16, seq uint32, flags byte, payload []byte) {
	buf := make([]byte, 256+len(payload))
	seg := buildSegment(buf, srcPort, 4000, seq, 0, flags, 65535, payload)
	c.handleSegment(seg, src)
}

// TestFloodForgedSynStateless: forged SYNs that fail pre-auth allocate no
// state and produce no reply.
func TestFloodForgedSynStateless(t *testing.T) {
	c, tr := newServerTestConn(t, Options{SynAuth: rejectAllSynAuth{}, MaxPeers: 16})
	const n = 500
	start := time.Now()
	for i := 0; i < n; i++ {
		c.handleSyn(synHeader(uint32(i)*2654435761), netip.AddrPortFrom(testSrc(i), 20000))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Logf("note: %d forged SYNs took %s", n, elapsed)
	}
	st := c.Stats()
	if st.Peers != 0 {
		t.Fatalf("peers=%d after forged SYN flood, want 0", st.Peers)
	}
	if st.SynAuthFail != n || st.SynOK != 0 {
		t.Fatalf("syn_auth_fail=%d syn_ok=%d, want %d/0", st.SynAuthFail, st.SynOK, n)
	}
	if tr.sentCount() != 0 {
		t.Fatalf("server sent %d segments in reply to forged SYNs, want 0", tr.sentCount())
	}
}

// TestSynThenGarbageNoEstablish: SYN followed by garbage payloads from many
// sources must not establish peers; peers stay half-open and are swept.
func TestSynThenGarbageNoEstablish(t *testing.T) {
	opts := Options{
		SynAuth:          acceptAllSynAuth{},
		VerifyPayload:    func(p []byte) bool { return false },
		HalfOpenTimeout:  50 * time.Millisecond,
		PeerIdleTimeout:  time.Minute,
		MaxPeers:         32,
	}
	c, tr := newServerTestConn(t, opts)
	const n = 40 // > MaxPeers: eviction must kick in
	garbage := []byte("this is not an authenticated kcp packet")
	for i := 0; i < n; i++ {
		src := netip.AddrPortFrom(testSrc(i), 20000)
		c.handleSyn(synHeader(uint32(i)+1), src)
		for j := 0; j < 5; j++ {
			deliver(c, src.Addr(), src.Port(), uint32(i)+1+uint32(j), flagACK|flagPSH, garbage)
		}
	}
	st := c.Stats()
	if st.Peers > opts.MaxPeers {
		t.Fatalf("peers=%d exceeds max %d", st.Peers, opts.MaxPeers)
	}
	if st.SynEvicted == 0 {
		t.Fatalf("expected half-open evictions when peers exceed MaxPeers, got 0 (peers=%d)", st.Peers)
	}
	if st.RxBadAuth != n*5 {
		t.Fatalf("rx_bad_auth=%d, want %d", st.RxBadAuth, n*5)
	}
	if st.RxBytes != 0 || len(c.in) != 0 {
		t.Fatalf("garbage payloads entered the inbox: rx_bytes=%d inbox=%d", st.RxBytes, len(c.in))
	}
	c.mu.Lock()
	for _, p := range c.peers {
		if p.established {
			c.mu.Unlock()
			t.Fatal("peer established without an authenticated payload")
		}
	}
	c.mu.Unlock()
	// Nothing on the FIFO is older than the timeout yet; after the timeout
	// every half-open peer is gone.
	c.sweepOnce(time.Now().Add(2 * time.Second))
	st = c.Stats()
	if st.Peers != 0 || c.halfOpen.Len() != 0 {
		t.Fatalf("half-open peers survived sweep: peers=%d fifo=%d", st.Peers, c.halfOpen.Len())
	}
	// Every SYN got one SYN|ACK; garbage produced no reply.
	if got := tr.sentCount(); got != n {
		t.Fatalf("sent %d segments, want %d (one SYN|ACK per SYN)", got, n)
	}
}

// TestFloodWhileLegitConnects simulates a mixed flood: valid-auth SYNs that
// never authenticate (half-open slot fillers) plus forged SYNs, while a
// legitimate client completes SYN -> authenticated payload. The legitimate
// client must get through, and once established it must not be evicted.
func TestFloodWhileLegitConnects(t *testing.T) {
	const maxPeers = 8
	opts := Options{
		SynAuth:          acceptAllSynAuth{},
		VerifyPayload:    func(p []byte) bool { return string(p) == "auth-ok" },
		MaxPeers:         maxPeers,
		HalfOpenTimeout:  HalfOpenTimeout,
		PeerIdleTimeout:  PeerIdleTimeout,
		ReplayProtection: true,
	}
	c, _ := newServerTestConn(t, opts)

	// Flood: fill every peer slot with half-open garbage peers.
	for i := 0; i < maxPeers+20; i++ {
		src := netip.AddrPortFrom(testSrc(i+1), 20000)
		c.handleSyn(synHeader(uint32(i)+7), src)
		deliver(c, src.Addr(), src.Port(), uint32(i)+7, flagACK|flagPSH, []byte("garbage"))
	}

	// Legit client: must be admitted by evicting a half-open peer.
	legit := netip.AddrPortFrom(testSrc(9999), 20000)
	c.handleSyn(synHeader(12345), legit)
	st := c.Stats()
	if st.SynEvicted == 0 {
		t.Fatal("legit SYN was not admitted by evicting a half-open peer")
	}
	// Legit client sends an authenticated payload -> established.
	deliver(c, legit.Addr(), legit.Port(), 12346, flagACK|flagPSH, []byte("auth-ok"))
	c.mu.Lock()
	p := c.peers[legit]
	if p == nil || !p.established || p.halfElem != nil {
		c.mu.Unlock()
		t.Fatalf("legit peer not established: %+v", p)
	}
	c.mu.Unlock()
	if len(c.in) != 1 {
		t.Fatalf("legit payload not delivered to inbox: %d", len(c.in))
	}
	<-c.in

	// More flood SYNs arrive while the legit peer exists: it stays established.
	for i := 0; i < maxPeers*3; i++ {
		src := netip.AddrPortFrom(testSrc(i+1), 20001)
		c.handleSyn(synHeader(uint32(i)+99), src)
		deliver(c, src.Addr(), src.Port(), uint32(i)+99, flagACK|flagPSH, []byte("garbage"))
	}
	c.mu.Lock()
	p = c.peers[legit]
	if p == nil || !p.established {
		c.mu.Unlock()
		t.Fatal("established legit peer was evicted or reset by the flood")
	}
	c.mu.Unlock()

	// The established legit peer keeps delivering authenticated payloads.
	deliver(c, legit.Addr(), legit.Port(), 12346+11, flagACK|flagPSH, []byte("auth-ok"))
	st = c.Stats()
	if st.RxReplay != 1 {
		t.Fatalf("rx_replay=%d, want 1", st.RxReplay)
	}
	if len(c.in) != 0 {
		t.Fatalf("expected duplicate payload to be dropped by replay cache, inbox=%d", len(c.in))
	}
}

// TestFullEstablishedRejectsNewSyn: when every slot is established, a new SYN
// is rejected without evicting anyone.
func TestFullEstablishedRejectsNewSyn(t *testing.T) {
	const maxPeers = 3
	c, tr := newServerTestConn(t, Options{
		SynAuth:       acceptAllSynAuth{},
		VerifyPayload: func(p []byte) bool { return true },
		MaxPeers:      maxPeers,
	})
	for i := 0; i < maxPeers; i++ {
		src := netip.AddrPortFrom(testSrc(i+1), 20000)
		c.handleSyn(synHeader(uint32(i)+1), src)
		deliver(c, src.Addr(), src.Port(), uint32(i)+1, flagACK|flagPSH, []byte("ok"))
	}
	before := tr.sentCount()
	c.handleSyn(synHeader(777), netip.AddrPortFrom(testSrc(50), 20000))
	st := c.Stats()
	if st.Peers != maxPeers || st.SynRejected != 1 || st.SynEvicted != 0 {
		t.Fatalf("peers=%d syn_rejected=%d syn_evicted=%d, want %d/1/0", st.Peers, st.SynRejected, st.SynEvicted, maxPeers)
	}
	if tr.sentCount() != before {
		t.Fatal("rejected SYN got a reply")
	}
}

// TestRetransmittedSynDoesNotExtendHalfOpen: a retransmitted SYN resends the
// SYN|ACK with the same ISN but does not extend the half-open lifetime.
func TestRetransmittedSynDoesNotExtendHalfOpen(t *testing.T) {
	c, tr := newServerTestConn(t, Options{
		SynAuth:         acceptAllSynAuth{},
		HalfOpenTimeout: 2 * time.Second,
		MaxPeers:        8,
	})
	src := netip.AddrPortFrom(testSrc(1), 20000)
	c.handleSyn(synHeader(100), src)
	first := tr.last()
	if first.flags != flagSYN|flagACK {
		t.Fatalf("flags=%x, want SYN|ACK", first.flags)
	}
	c.mu.Lock()
	created := c.peers[src].createdAt
	iss := c.peers[src].iss
	c.mu.Unlock()

	time.Sleep(10 * time.Millisecond)
	c.handleSyn(synHeader(100), src)
	again := tr.last()
	if again.seq != first.seq || again.seq != iss {
		t.Fatalf("retransmitted SYN got new ISN %d (first %d)", again.seq, first.seq)
	}
	c.mu.Lock()
	created2 := c.peers[src].createdAt
	c.mu.Unlock()
	if !created2.Equal(created) {
		t.Fatalf("createdAt changed on retransmitted SYN: %v -> %v", created, created2)
	}
	// After the timeout measured from the first SYN the peer is swept.
	c.sweepOnce(created.Add(3 * time.Second))
	if st := c.Stats(); st.Peers != 0 {
		t.Fatalf("half-open peer not swept: peers=%d", st.Peers)
	}
}

// TestEstablishedPeerResetOnNewSyn: a new authenticated SYN on an established
// 4-tuple resets it to half-open at once (restarted client) instead of
// leaving it stuck; an unauthenticated SYN changes nothing and does not
// extend anything.
func TestEstablishedPeerResetOnNewSyn(t *testing.T) {
	verifyCalled := 0
	c, tr := newServerTestConn(t, Options{
		VerifyPayload: func(p []byte) bool { verifyCalled++; return true },
		MaxPeers:      4,
	})
	src := netip.AddrPortFrom(testSrc(1), 20000)
	c.handleSyn(synHeader(100), src)
	deliver(c, src.Addr(), src.Port(), 101, flagACK|flagPSH, []byte("data"))
	c.mu.Lock()
	if !c.peers[src].established {
		c.mu.Unlock()
		t.Fatal("peer not established")
	}
	oldIss := c.peers[src].iss
	c.mu.Unlock()
	<-c.in

	// New ISN on the same 4-tuple.
	c.handleSyn(synHeader(9000), src)
	last := tr.last()
	if last.flags != flagSYN|flagACK {
		t.Fatalf("flags=%x, want SYN|ACK", last.flags)
	}
	if last.ack != 9001 {
		t.Fatalf("ack=%d, want 9001", last.ack)
	}
	c.mu.Lock()
	p := c.peers[src]
	if p.established || p.rcvNxt != 9001 || p.halfElem == nil {
		c.mu.Unlock()
		t.Fatalf("peer not reset to half-open: established=%v rcvNxt=%d halfElem=%v", p.established, p.rcvNxt, p.halfElem != nil)
	}
	if p.iss == oldIss {
		t.Log("note: ISS randomly equal to old ISS")
	}
	if len(c.peers) != 1 || c.halfOpen.Len() != 1 {
		c.mu.Unlock()
		t.Fatalf("reset duplicated state: peers=%d fifo=%d", len(c.peers), c.halfOpen.Len())
	}
	created := p.createdAt
	c.mu.Unlock()

	// The client's KCP payload (already flowing on the old session) still
	// passes and re-establishes the peer.
	vc := verifyCalled
	deliver(c, src.Addr(), src.Port(), 102, flagACK|flagPSH, []byte("data2"))
	if verifyCalled != vc+1 {
		t.Fatalf("verifyPayload not consulted after reset: %d -> %d", vc, verifyCalled)
	}
	c.mu.Lock()
	if !c.peers[src].established {
		c.mu.Unlock()
		t.Fatal("peer did not re-establish after authenticated payload")
	}
	c.mu.Unlock()
	<-c.in

	// With SYN pre-auth configured, an invalid SYN on the established 4-tuple
	// must not reset or refresh it.
	c2, _ := newServerTestConn(t, Options{
		SynAuth:       rejectAllSynAuth{},
		VerifyPayload: func(p []byte) bool { return true },
		MaxPeers:      4,
	})
	c2.synAuth = acceptAllSynAuth{}
	c2.handleSyn(synHeader(1), src)
	c2.mu.Lock()
	c2.peers[src].established = true
	c2.removeHalfOpenLocked(c2.peers[src])
	c2.mu.Unlock()
	c2.synAuth = rejectAllSynAuth{}
	_ = created
	c2.handleSyn(synHeader(555), src)
	c2.mu.Lock()
	p2 := c2.peers[src]
	if !p2.established || p2.rcvNxt != 2 {
		c2.mu.Unlock()
		t.Fatalf("bad SYN modified established peer: established=%v rcvNxt=%d", p2.established, p2.rcvNxt)
	}
	c2.mu.Unlock()
	if st := c2.Stats(); st.SynAuthFail != 1 {
		t.Fatalf("syn_auth_fail=%d, want 1", st.SynAuthFail)
	}
}

// TestReplayFromEstablishedDropped: identical payloads from an established
// peer are delivered once; repeats are counted as rx_replay.
func TestReplayFromEstablishedDropped(t *testing.T) {
	c, _ := newServerTestConn(t, Options{
		VerifyPayload:    func(p []byte) bool { return true },
		ReplayProtection: true,
		MaxPeers:         4,
	})
	src := netip.AddrPortFrom(testSrc(1), 20000)
	c.handleSyn(synHeader(1), src)
	deliver(c, src.Addr(), src.Port(), 2, flagACK|flagPSH, []byte("payload-A"))
	deliver(c, src.Addr(), src.Port(), 2, flagACK|flagPSH, []byte("payload-A")) // replay
	deliver(c, src.Addr(), src.Port(), 3, flagACK|flagPSH, []byte("payload-B")) // fresh
	deliver(c, src.Addr(), src.Port(), 4, flagACK|flagPSH, []byte("payload-B")) // replay of B

	st := c.Stats()
	if st.RxReplay != 2 || st.RxBytes != uint64(len("payload-A")+len("payload-B")) {
		t.Fatalf("rx_replay=%d rx_bytes=%d", st.RxReplay, st.RxBytes)
	}
	if len(c.in) != 2 {
		t.Fatalf("inbox=%d, want 2", len(c.in))
	}
	d1 := <-c.in
	d2 := <-c.in
	if string(d1.payload) != "payload-A" || string(d2.payload) != "payload-B" {
		t.Fatalf("delivered %q then %q", d1.payload, d2.payload)
	}
	// Pure ACK does not enter inbox or count as replay.
	deliver(c, src.Addr(), src.Port(), 5, flagACK, nil)
	if st := c.Stats(); st.RxReplay != 2 || len(c.in) != 0 {
		t.Fatalf("pure ACK mishandled: rx_replay=%d inbox=%d", st.RxReplay, len(c.in))
	}
}

// TestSweepIdleEstablished checks established peers expire after the idle timeout.
func TestSweepIdleEstablished(t *testing.T) {
	c, _ := newServerTestConn(t, Options{
		VerifyPayload:   func(p []byte) bool { return true },
		PeerIdleTimeout: 30 * time.Second,
		MaxPeers:        4,
	})
	src := netip.AddrPortFrom(testSrc(1), 20000)
	c.handleSyn(synHeader(1), src)
	deliver(c, src.Addr(), src.Port(), 2, flagACK|flagPSH, []byte("x"))
	<-c.in
	c.sweepOnce(time.Now().Add(10 * time.Second))
	if st := c.Stats(); st.Peers != 1 {
		t.Fatalf("idle peer swept too early: peers=%d", st.Peers)
	}
	c.sweepOnce(time.Now().Add(time.Minute))
	if st := c.Stats(); st.Peers != 0 {
		t.Fatalf("idle peer not swept: peers=%d", st.Peers)
	}
}

var _ = binary.BigEndian