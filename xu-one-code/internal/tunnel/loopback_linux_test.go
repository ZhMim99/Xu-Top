//go:build linux

package tunnel

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type testLogger struct {
	t *testing.T
}

func (l testLogger) Write(p []byte) (int, error) {
	l.t.Logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// TestTunnelLoopbackIPv4 runs the whole stack on 127.0.0.1: FakeTCP raw
// sockets -> KCP (stream mode) -> TLS 1.3 mutual pinning -> smux v2 -> SOCKS5
// on the client -> dial target on the server -> local echo server.
// It needs CAP_NET_RAW (root in a user+net namespace is enough) and is skipped
// otherwise.
func TestTunnelLoopbackIPv4(t *testing.T) {
	runTunnelLoopback(t, "127.0.0.1", 34111)
}

// TestTunnelLoopbackIPv6 runs the same stack over ::1 (IPv6 raw sockets).
func TestTunnelLoopbackIPv6(t *testing.T) {
	if !ipv6LoopbackAvailable() {
		t.Skip("::1 is not available in this network namespace")
	}
	runTunnelLoopback(t, "::1", 34112)
}

func ipv6LoopbackAvailable() bool {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func runTunnelLoopback(t *testing.T, host string, fakePort int) {
	t.Helper()
	logger := log.New(testLogger{t}, "", 0)

	// 1) Plain TCP echo target on the server side.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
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

	// 2) Certificates and pins.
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 3) Tunnel server.
	srv, err := NewServer(ServerConfig{
		Listen:      host,
		Port:        fakePort,
		CertFile:    filepath.Join(dir, "server.crt"),
		KeyFile:     filepath.Join(dir, "server.key"),
		ClientPin:   cPin,
		MTU:         DefaultMTU,
		MaxSessions: 4,
		PSK:         testPSK,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv.AllowLocalTargets = true // echo target is on loopback
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Run(ctx) }()

	// 4) Tunnel client with SOCKS5 on a free loopback port.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := probe.Addr().String()
	_ = probe.Close()

	fakeAddr := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(fakePort))
	cli, err := NewClient(ClientConfig{
		Server:      fakeAddr,
		CertPin:     sPin,
		ClientCert:  string(cCert),
		ClientKey:   string(cKey),
		SocksListen: socksAddr,
		MTU:         DefaultMTU,
		PSK:         testPSK,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	cliErr := make(chan error, 1)
	go func() { cliErr <- cli.Run(ctx) }()

	// Give the server a moment to fail on missing CAP_NET_RAW.
	select {
	case err := <-srvErr:
		if err != nil {
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

	// 5) Wait until the tunnel is up and the SOCKS5 CONNECT succeeds.
	echoAddr := echoLn.Addr().(*net.TCPAddr)
	var conn net.Conn
	deadline := time.Now().Add(25 * time.Second)
	for {
		c, err := socksConnect(socksAddr, echoAddr)
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("tunnel did not come up: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	defer conn.Close()

	// 6) Echo round trip.
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("hello-xu-one")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len("hello-xu-one"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(got) != "hello-xu-one" {
		t.Fatalf("echo mismatch: %q", got)
	}

	// 7) Half close: shutdown our write side, the echo server then closes, and
	// we must receive EOF after the echoed bytes.
	if _, err := conn.Write([]byte("tail")); err != nil {
		t.Fatalf("write tail: %v", err)
	}
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("unexpected conn type %T", conn)
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	rest, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read after CloseWrite: %v", err)
	}
	if string(rest) != "tail" {
		t.Fatalf("expected %q, got %q", "tail", rest)
	}

	cancel()
	waitClosed := func(ch chan error, name string) {
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("%s returned error: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s did not stop", name)
		}
	}
	waitClosed(cliErr, "client")
	waitClosed(srvErr, "server")
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// socksConnect performs a SOCKS5 greeting + CONNECT to target on the local
// SOCKS5 listener and returns the established connection.
func socksConnect(socksAddr string, target *net.TCPAddr) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", socksAddr, time.Second)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(12 * time.Second))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		_ = c.Close()
		return nil, err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(c, greeting[:]); err != nil {
		_ = c.Close()
		return nil, err
	}
	req := []byte{5, 1, 0}
	if ip4 := target.IP.To4(); ip4 != nil {
		req = append(req, AtypIPv4)
		req = append(req, ip4...)
	} else {
		req = append(req, AtypIPv6)
		req = append(req, target.IP.To16()...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(target.Port))
	if _, err := c.Write(req); err != nil {
		_ = c.Close()
		return nil, err
	}
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err != nil {
		_ = c.Close()
		return nil, err
	}
	if rep[1] != 0 {
		_ = c.Close()
		return nil, errors.New("socks5 connect failed with reply code " + strconv.Itoa(int(rep[1])))
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}