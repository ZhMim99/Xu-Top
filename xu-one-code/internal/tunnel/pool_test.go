package tunnel

import (
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xtaci/kcp-go/v5"
)

func TestSessionPoolConfig(t *testing.T) {
	base := ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK}
	for _, tc := range []struct {
		in   int
		want int
		ok   bool
	}{
		{0, DefaultSessionPool, true},
		{1, 1, true},
		{4, 4, true},
		{8, 8, true},
		{-1, 0, false},
		{9, 0, false},
	} {
		c := base
		c.SessionPool = tc.in
		err := c.Normalize()
		if tc.ok {
			if err != nil {
				t.Fatalf("session_pool=%d: unexpected error %v", tc.in, err)
			}
			if c.SessionPool != tc.want {
				t.Fatalf("session_pool=%d normalized to %d, want %d", tc.in, c.SessionPool, tc.want)
			}
		} else if err == nil {
			t.Fatalf("session_pool=%d: want error, got nil", tc.in)
		}
	}
	// Bundle round-trip preserves session_pool.
	c := base
	c.SessionPool = 6
	bundle, err := c.EncodeBundle()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionPool != 6 {
		t.Fatalf("bundle session_pool = %d, want 6", got.SessionPool)
	}
}

func TestKCPWaitSndHelper(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Skipf("listen udp: %v", err)
	}
	defer conn.Close()
	ks, err := kcp.NewConn2(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9}, nil, 10, 3, conn)
	if err != nil {
		t.Skipf("kcp conn: %v", err)
	}
	defer ks.Close()
	if got := kcpWaitSnd(ks); got < 0 {
		t.Fatalf("kcpWaitSnd returned %d: kcp-go UDPSession.kcp layout changed", got)
	}

	// Exercise the diagnostics dump with a real KCP session (fake smux/pc
	// omitted; the dump must still print per-session WaitSnd/SRTT/global
	// retrans and a goroutine stack).
	diagFile := filepath.Join(t.TempDir(), "diag.log")
	t.Setenv("XU_DIAG_FILE", diagFile)
	c := &Client{logger: log.New(io.Discard, "", 0)}
	slot := &sessionSlot{id: 0}
	slot.set(&clientSession{id: 0, owner: c, d: &dialedSession{ks: ks}})
	c.slots = []*sessionSlot{slot}
	c.dumpDiagnostics("unit-test timeout")
	raw, err := os.ReadFile(diagFile)
	if err != nil {
		t.Fatalf("read diagnostics: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"reason: unit-test timeout",
		"session[0]:",
		"waitsnd=",
		"srtt_ms=",
		"retrans_global=",
		"goroutine ",
		"===== end diagnostics =====",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("diagnostics missing %q:\n%s", want, text)
		}
	}
}
