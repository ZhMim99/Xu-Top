package faketcp

import (
	"net"
	"net/netip"
	"testing"
)

// TestPeerWireStatsReorderVsLoss verifies that an out-of-order segment that
// arrives late is no longer counted as raw path loss, while bytes that never
// arrive stay missing.
func TestPeerWireStatsReorderVsLoss(t *testing.T) {
	c, _ := newServerTestConn(t, Options{MaxPeers: 8})
	src := testSrc(1)
	raddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(src, 20000))

	deliver(c, src, 20000, 100, flagSYN, nil) // server rcvNxt = 101

	p1 := make([]byte, 100)
	p2 := make([]byte, 100)
	p3 := make([]byte, 100)
	deliver(c, src, 20000, 101, flagPSH, p1)
	// p3 arrives before p2: a temporary 100-byte hole.
	deliver(c, src, 20000, 301, flagPSH, p3)
	missing, data, ok := c.PeerWireStats(raddr)
	if !ok || missing != 100 || data != 200 {
		t.Fatalf("after reorder: ok=%t missing=%d data=%d, want true/100/200", ok, missing, data)
	}
	// Late p2 fills the hole: it was reordering, not loss.
	deliver(c, src, 20000, 201, flagPSH, p2)
	missing, data, ok = c.PeerWireStats(raddr)
	if !ok || missing != 0 || data != 300 {
		t.Fatalf("after late segment: ok=%t missing=%d data=%d, want true/0/300", ok, missing, data)
	}
	// Skip seq 401..500 entirely (a real lost segment), then receive 501.
	deliver(c, src, 20000, 501, flagPSH, p1)
	missing, data, ok = c.PeerWireStats(raddr)
	if !ok || missing != 100 || data != 400 {
		t.Fatalf("after real loss: ok=%t missing=%d data=%d, want true/100/400", ok, missing, data)
	}
	if got := c.PeerGapRatio(raddr); got < 0.19 || got > 0.21 {
		t.Fatalf("PeerGapRatio=%v, want about 0.20", got)
	}
}
