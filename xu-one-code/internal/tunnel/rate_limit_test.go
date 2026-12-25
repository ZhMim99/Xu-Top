package tunnel

import (
	"net"
	"testing"
)

func TestClientRateLimitersSharePerClient(t *testing.T) {
	m := newClientRateLimiters(125000) // 1 Mbps
	a1 := &net.UDPAddr{IP: net.ParseIP("2001:db8:1:2::10"), Port: 4000}
	a2 := &net.UDPAddr{IP: net.ParseIP("2001:db8:1:2::20"), Port: 4000} // same /64
	b := &net.UDPAddr{IP: net.ParseIP("2001:db8:1:3::10"), Port: 4000}  // different /64
	v4a := &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 4000}
	v4b := &net.UDPAddr{IP: net.ParseIP("192.0.2.11"), Port: 4000}

	k1 := m.acquire(a1)
	k2 := m.acquire(a2)
	if k1 != k2 {
		t.Fatalf("IPv6 /64 sessions got different keys: %q vs %q", k1, k2)
	}
	lim1 := m.forAddr(a1)
	if lim1 == nil || lim1 != m.forAddr(a2) {
		t.Fatal("sessions in the same /64 must share one limiter")
	}
	kb := m.acquire(b)
	if lim1 == m.forAddr(b) {
		t.Fatal("different clients must not share a limiter")
	}
	kv := m.acquire(v4a)
	if lim1 == m.forAddr(v4a) {
		t.Fatal("IPv4 client must not share an IPv6 client's limiter")
	}
	m.acquire(v4b)
	if m.forAddr(v4a) == m.forAddr(v4b) {
		t.Fatal("distinct IPv4 clients must not share a limiter")
	}

	// Two refs on /64: releasing one keeps the shared bucket alive.
	m.release(k1)
	if m.forAddr(a1) != lim1 {
		t.Fatal("limiter deleted while a second session still uses it")
	}
	m.release(k2)
	if m.forAddr(a1) != nil {
		t.Fatal("limiter not deleted after its last session released it")
	}
	m.release(kb)
	m.release(kv)
	if m.forAddr(v4a) != nil {
		t.Fatal("idle IPv4 limiter not deleted")
	}
}

func TestClientRateLimitersDisabledWhenZeroRate(t *testing.T) {
	if m := newClientRateLimiters(0); m != nil {
		t.Fatal("zero rate must disable shared limiter")
	}
	var m *clientRateLimiters
	if k := m.acquire(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}); k != "" {
		t.Fatalf("nil manager acquire returned key %q", k)
	}
	m.release("")
	if m.forAddr(nil) != nil {
		t.Fatal("nil manager returned a limiter")
	}
}
