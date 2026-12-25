//go:build linux

package faketcp

import (
	"bytes"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

// TestLoopbackEcho exercises the full fake TCP path on 127.0.0.1: listen,
// handshake, 100 datagrams echoed back, read deadline, and clean close.
// It needs CAP_NET_RAW (run as root or inside `unshare -Urn`); otherwise skipped.
func TestLoopbackEcho(t *testing.T) {
	const port = 41234
	srv, err := Listen(net.ParseIP("127.0.0.1"), port)
	if err != nil {
		t.Skipf("cannot open raw socket (need root/CAP_NET_RAW): %v", err)
	}
	defer srv.Close()

	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := srv.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := srv.WriteTo(buf[:n], addr); err != nil {
				t.Logf("server echo: %v", err)
			}
		}
	}()

	serverAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	cli, err := Dial(serverAddr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	if got := cli.LocalAddr().(*net.UDPAddr); got.Port < 20000 || got.Port > 29999 {
		t.Fatalf("client port %d outside 20000-29999", got.Port)
	}
	if s := srv.Stats(); s.SynOK != 1 || s.Peers != 1 {
		t.Fatalf("server stats after handshake: SynOK=%d Peers=%d, want 1/1", s.SynOK, s.Peers)
	}

	buf := make([]byte, 4096)
	for i := 0; i < 100; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, 64+i)
		if _, err := cli.WriteTo(payload, serverAddr); err != nil {
			t.Fatalf("WriteTo #%d: %v", i, err)
		}
		if err := cli.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		n, from, err := cli.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		if !bytes.Equal(buf[:n], payload) {
			t.Fatalf("echo #%d mismatch: got %d bytes, want %d", i, n, len(payload))
		}
		if ua, ok := from.(*net.UDPAddr); !ok || !ua.IP.Equal(serverAddr.IP) || ua.Port != port {
			t.Fatalf("echo #%d from %v, want %v", i, from, serverAddr)
		}
	}

	// After the deadline passes ReadFrom must time out.
	if err := cli.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.ReadFrom(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("ReadFrom after deadline: err = %v, want os.ErrDeadlineExceeded", err)
	}
	// A zero deadline disables it again.
	if err := cli.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.WriteTo([]byte("after-timeout"), serverAddr); err != nil {
		t.Fatalf("WriteTo after timeout: %v", err)
	}
	if err := cli.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := cli.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "after-timeout" {
		t.Fatalf("ReadFrom after clearing deadline: n=%d err=%v payload=%q", n, err, buf[:n])
	}

	// Oversized payloads are rejected.
	if _, err := cli.WriteTo(make([]byte, MaxPayload+1), serverAddr); err == nil {
		t.Fatal("WriteTo accepted MaxPayload+1 bytes")
	}

	cs := cli.Stats()
	ss := srv.Stats()
	t.Logf("client stats: %+v", cs)
	t.Logf("server stats: %+v", ss)
	// Client sent ACK + 100 echoes (64+i bytes each) + "after-timeout".
	// (The SYN is sent before the counters are wired up and is not counted;
	// only payload bytes are counted in TxBytes.)
	wantTxBytes := uint64(0)
	for i := 0; i < 100; i++ {
		wantTxBytes += uint64(64 + i)
	}
	wantTxBytes += uint64(len("after-timeout"))
	if cs.TxSegments != 1+100+1 || cs.TxBytes != wantTxBytes {
		t.Fatalf("client TxSegments/TxBytes = %d/%d, want %d/%d", cs.TxSegments, cs.TxBytes, 102, wantTxBytes)
	}
	// Server sent SYN|ACK + 101 echoes.
	if ss.TxSegments != 1+101 || ss.TxBytes != wantTxBytes {
		t.Fatalf("server TxSegments/TxBytes = %d/%d, want %d/%d", ss.TxSegments, ss.TxBytes, 102, wantTxBytes)
	}
	if ss.RxDropped != 0 || ss.RxBad != 0 {
		t.Fatalf("server dropped=%d bad=%d, want 0/0", ss.RxDropped, ss.RxBad)
	}

	if err := cli.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := cli.ReadFrom(buf); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("ReadFrom after Close: err = %v, want net.ErrClosed", err)
	}
	if _, err := cli.WriteTo([]byte("x"), serverAddr); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("WriteTo after Close: err = %v, want net.ErrClosed", err)
	}
}

// TestLoopbackEchoIPv6 exercises the IPv6 raw-socket transport (including the
// batched ReadBatch/recvmmsg receive path used by the production servers on
// IPv6) over ::1.
func TestLoopbackEchoIPv6(t *testing.T) {
	const port = 41237
	ip := net.ParseIP("::1")
	srv, err := Listen(ip, port)
	if err != nil {
		t.Skipf("cannot open IPv6 raw socket: %v", err)
	}
	defer srv.Close()

	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := srv.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := srv.WriteTo(buf[:n], addr); err != nil {
				t.Logf("server echo: %v", err)
			}
		}
	}()

	serverAddr := &net.UDPAddr{IP: ip, Port: port}
	cli, err := Dial(serverAddr)
	if err != nil {
		t.Fatalf("Dial IPv6: %v", err)
	}
	defer cli.Close()

	buf := make([]byte, 4096)
	for i := 0; i < 16; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, 64+i)
		if _, err := cli.WriteTo(payload, serverAddr); err != nil {
			t.Fatalf("WriteTo #%d: %v", i, err)
		}
		if err := cli.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, from, err := cli.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		if !bytes.Equal(buf[:n], payload) {
			t.Fatalf("echo #%d mismatch: got %d bytes, want %d", i, n, len(payload))
		}
		if ua, ok := from.(*net.UDPAddr); !ok || !ua.IP.Equal(ip) || ua.Port != port {
			t.Fatalf("echo #%d from %v, want %v", i, from, serverAddr)
		}
	}
	if ss := srv.Stats(); ss.RxDropped != 0 || ss.RxBad != 0 || ss.Peers != 1 {
		t.Fatalf("server stats=%+v, want 1 peer and no drops/bad packets", ss)
	}
}

// TestDialNoServerTimesOut checks that Dial gives up when nothing answers.
// It waits ~5s (5 SYN attempts of 1s).
func TestDialNoServerTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	probe, err := Listen(net.ParseIP("127.0.0.1"), 41235)
	if err != nil {
		t.Skipf("cannot open raw socket (need root/CAP_NET_RAW): %v", err)
	}
	probe.Close()
	start := time.Now()
	cli, err := Dial(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41236})
	if err == nil {
		cli.Close()
		t.Fatal("Dial succeeded with no server listening")
	}
	t.Logf("Dial failed after %s: %v", time.Since(start).Round(100*time.Millisecond), err)
	if d := time.Since(start); d < 4*time.Second || d > 8*time.Second {
		t.Fatalf("Dial took %s, want about 5s", d)
	}
}
