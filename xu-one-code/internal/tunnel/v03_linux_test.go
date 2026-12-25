//go:build linux

package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"io"
	"log"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// safeBuf is a goroutine-safe log sink.
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type v03Env struct {
	dir                      string
	sCert, sKey, cCert, cKey []byte
	sPin, cPin               string
	echoAddr                 *net.TCPAddr
}

func newV03Env(t *testing.T) *v03Env {
	t.Helper()
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	sCert, sKey, err := GenerateCert("xu-one-server", x509.ExtKeyUsageServerAuth)
	if err != nil {
		t.Fatal(err)
	}
	cCert, cKey, err := GenerateCert("xu-one-client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatal(err)
	}
	sPin, err := CertPin(sCert)
	if err != nil {
		t.Fatal(err)
	}
	cPin, err := CertPin(cCert)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "server.crt"), sCert)
	writeTestFile(t, filepath.Join(dir, "server.key"), sKey)
	return &v03Env{dir: dir, sCert: sCert, sKey: sKey, cCert: cCert, cKey: cKey, sPin: sPin, cPin: cPin, echoAddr: echoLn.Addr().(*net.TCPAddr)}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func (e *v03Env) startServer(ctx context.Context, port int, psk string, maxSessions int, w io.Writer) (*Server, chan error) {
	srv, err := NewServer(ServerConfig{
		Listen:      "127.0.0.1",
		Port:        port,
		CertFile:    filepath.Join(e.dir, "server.crt"),
		KeyFile:     filepath.Join(e.dir, "server.key"),
		ClientPin:   e.cPin,
		MTU:         DefaultMTU,
		MaxSessions: maxSessions,
		PSK:         psk,
	}, log.New(w, "SRV ", 0))
	if err != nil {
		return nil, nil
	}
	srv.AllowLocalTargets = true
	ch := make(chan error, 1)
	go func() { ch <- srv.Run(ctx) }()
	return srv, ch
}

func (e *v03Env) startClient(ctx context.Context, port int, psk string, socksAddr string, w io.Writer) (*Client, chan error, error) {
	cli, err := NewClient(ClientConfig{
		Server:      net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		CertPin:     e.sPin,
		ClientCert:  string(e.cCert),
		ClientKey:   string(e.cKey),
		SocksListen: socksAddr,
		MTU:         DefaultMTU,
		PSK:         psk,
	}, log.New(w, "CLI ", 0))
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan error, 1)
	go func() { ch <- cli.Run(ctx) }()
	return cli, ch, nil
}

// waitEcho waits until a SOCKS5 connection through the tunnel echoes data.
func waitEcho(socksAddr string, echoAddr *net.TCPAddr, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		conn, err := socksConnect(socksAddr, echoAddr)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			msg := []byte("ping-v03")
			if _, err = conn.Write(msg); err == nil {
				got := make([]byte, len(msg))
				if _, err = io.ReadFull(conn, got); err == nil && string(got) == string(msg) {
					err = nil
				} else if err == nil {
					err = io.ErrUnexpectedEOF
				}
			}
			_ = conn.Close()
			if err == nil {
				return nil
			}
		}
		lastErr = err
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func rawTCPChecksum(src, dst [4]byte, seg []byte) uint16 {
	var sum uint32
	sum += uint32(len(seg)) + 6
	add := func(b []byte) {
		for len(b) >= 2 {
			sum += uint32(b[0])<<8 | uint32(b[1])
			b = b[2:]
		}
		if len(b) == 1 {
			sum += uint32(b[0]) << 8
		}
	}
	add(src[:])
	add(dst[:])
	add(seg)
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// buildRawSegment builds a 20-byte TCP header + payload for 127.0.0.1 -> 127.0.0.1.
func buildRawSegment(srcPort, dstPort uint16, seq uint32, flags byte, payload []byte) []byte {
	seg := make([]byte, 20+len(payload))
	binary.BigEndian.PutUint16(seg[0:2], srcPort)
	binary.BigEndian.PutUint16(seg[2:4], dstPort)
	binary.BigEndian.PutUint32(seg[4:8], seq)
	binary.BigEndian.PutUint32(seg[8:12], 0)
	seg[12] = 5 << 4
	seg[13] = flags
	binary.BigEndian.PutUint16(seg[14:16], 65535)
	copy(seg[20:], payload)
	lo := [4]byte{127, 0, 0, 1}
	binary.BigEndian.PutUint16(seg[16:18], rawTCPChecksum(lo, lo, seg))
	return seg
}

const (
	rawFlagSYN = 0x02
	rawFlagACK = 0x10
	rawFlagPSH = 0x08
)

func randUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// TestTunnelFloodLegitClientConnects floods the server raw socket with forged
// SYNs (random ISNs, random source ports) each followed by garbage payloads,
// while a legitimate client connects through the tunnel and echoes data.
func TestTunnelFloodLegitClientConnects(t *testing.T) {
	env := newV03Env(t)
	const port = 34113
	srvLog := &safeBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, srvErr := env.startServer(ctx, port, testPSK, 8, srvLog)
	select {
	case err := <-srvErr:
		if err != nil {
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

	raw, err := net.ListenIP("ip4:tcp", &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skipf("cannot open raw socket for the flood: %v", err)
	}
	defer raw.Close()
	dst := &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}

	floodCtx, stopFlood := context.WithCancel(ctx)
	defer stopFlood()
	var floodSent int64
	var floodMu sync.Mutex
	floodDone := make(chan struct{})
	go func() {
		defer close(floodDone)
		garbage := []byte("not-a-valid-kcp-aead-packet-garbage-0123456789")
		for i := 0; floodCtx.Err() == nil; i++ {
			srcPort := uint16(30000 + (i*7919)%20000)
			seq := randUint32()
			syn := buildRawSegment(srcPort, port, seq, rawFlagSYN, nil)
			_, _ = raw.WriteToIP(syn, dst)
			// SYN followed by garbage data segments from the same 4-tuple.
			for k := 0; k < 3; k++ {
				g := buildRawSegment(srcPort, port, seq+1+uint32(k)*uint32(len(garbage)), rawFlagACK|rawFlagPSH, garbage)
				_, _ = raw.WriteToIP(g, dst)
			}
			floodMu.Lock()
			floodSent++
			floodMu.Unlock()
			if i%20 == 19 {
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	socksAddr := freeLoopbackAddr(t)
	cliLog := &safeBuf{}
	_, _, err = env.startClient(ctx, port, testPSK, socksAddr, cliLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitEcho(socksAddr, env.echoAddr, 25*time.Second); err != nil {
		stopFlood()
		t.Fatalf("legit client did not connect during the flood: %v\nclient log:\n%s\nserver log:\n%s", err, cliLog.String(), srvLog.String())
	}
	floodMu.Lock()
	n := floodSent
	floodMu.Unlock()
	if n == 0 {
		t.Fatal("flood did not send anything")
	}
	// A second echo request while the flood is still running.
	if err := waitEcho(socksAddr, env.echoAddr, 15*time.Second); err != nil {
		t.Fatalf("second echo failed during flood: %v", err)
	}
	stopFlood()
	<-floodDone
	t.Logf("flood: %d forged SYNs (+3 garbage segs each) while legit client connected; server stats line(s) in log:\n%s", n, lastStatsLine(srvLog.String()))
}

func lastStatsLine(logText string) string {
	lines := strings.Split(logText, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "stats peers=") {
			return lines[i]
		}
	}
	return "(no stats line yet)"
}

// TestTunnelReconnectAfterServerRestart restarts the server process (same
// port, same PSK) and checks that the running client reconnects on its own.
func TestTunnelReconnectAfterServerRestart(t *testing.T) {
	env := newV03Env(t)
	const port = 34114
	srvLog1 := &safeBuf{}
	ctx1, cancel1 := context.WithCancel(context.Background())
	_, srvErr1 := env.startServer(ctx1, port, testPSK, 8, srvLog1)
	select {
	case err := <-srvErr1:
		if err != nil {
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

	cliCtx, cancelCli := context.WithCancel(context.Background())
	defer cancelCli()
	socksAddr := freeLoopbackAddr(t)
	cliLog := &safeBuf{}
	_, cliErr, err := env.startClient(cliCtx, port, testPSK, socksAddr, cliLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitEcho(socksAddr, env.echoAddr, 25*time.Second); err != nil {
		cancel1()
		t.Fatalf("initial tunnel did not come up: %v\nclient log:\n%s", err, cliLog.String())
	}
	upsBefore := strings.Count(cliLog.String(), " up\n")

	// Simulate server restart.
	cancel1()
	select {
	case <-srvErr1:
	case <-time.After(10 * time.Second):
		t.Fatal("server 1 did not stop")
	}
	srvLog2 := &safeBuf{}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	_, srvErr2 := env.startServer(ctx2, port, testPSK, 8, srvLog2)
	if err := waitEcho(socksAddr, env.echoAddr, 50*time.Second); err != nil {
		cancel2()
		t.Fatalf("client did not recover after server restart: %v\nclient log:\n%s\nserver2 log:\n%s", err, cliLog.String(), srvLog2.String())
	}
	if n := strings.Count(cliLog.String(), " up\n"); n <= upsBefore {
		t.Fatalf("expected client session pool to rebuild after restart (up logs %d -> %d):\n%s", upsBefore, n, cliLog.String())
	}
	cancel2()
	<-srvErr2
	cancelCli()
	select {
	case <-cliErr:
	case <-time.After(10 * time.Second):
		t.Error("client did not stop")
	}
}

// TestTunnelWrongPSK: a client with the wrong PSK is rejected by the stateless
// SYN pre-auth (no state, no reply on the server), never establishes a tunnel,
// and the server logs syn_auth_fail > 0.
func TestTunnelWrongPSK(t *testing.T) {
	env := newV03Env(t)
	const port = 34115
	srvLog := &safeBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, srvErr := env.startServer(ctx, port, testPSK, 8, srvLog)
	select {
	case err := <-srvErr:
		if err != nil {
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

	badPSK, err := GeneratePSK()
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := freeLoopbackAddr(t)
	cliLog := &safeBuf{}
	_, _, err = env.startClient(ctx, port, badPSK, socksAddr, cliLog)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`syn_auth_fail=(\d+)`)
	deadline := time.Now().Add(15 * time.Second)
	ok := false
	for time.Now().Before(deadline) {
		if strings.Contains(cliLog.String(), "connect failed") && strings.Contains(cliLog.String(), "timed out") {
			m := re.FindStringSubmatch(lastStatsLine(srvLog.String()))
			if len(m) == 2 {
				if n, _ := strconv.Atoi(m[1]); n > 0 {
					ok = true
					break
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("wrong-PSK client was not rejected as expected\nclient log:\n%s\nserver log:\n%s", cliLog.String(), srvLog.String())
	}
	if conn, err := socksConnect(socksAddr, env.echoAddr); err == nil {
		_ = conn.Close()
		t.Fatal("SOCKS5 connect succeeded with a wrong PSK")
	} else if !strings.Contains(err.Error(), "tunnel not connected") && !strings.Contains(err.Error(), "reply code") {
		t.Logf("socks error (expected a failure): %v", err)
	}
}
