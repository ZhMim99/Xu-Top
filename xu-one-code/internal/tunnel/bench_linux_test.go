//go:build linux

package tunnel

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestThroughputBench measures single-stream upload throughput through the
// whole stack (SOCKS5 -> smux -> TLS 1.3 -> KCP (FEC 10/3, window 4096) ->
// FakeTCP) on loopback, typically under artificial loss installed with
// iptables -m statistic by the caller. It is skipped unless XU_BENCH_MB is set.
//
//	XU_BENCH_MB=16 XU_BENCH_RUNS=3 go test ./internal/tunnel -run TestThroughputBench -v
//
// The sender is credit-limited: after every 256 KiB block it waits for one
// ack byte from the sink. That keeps in-flight data small enough for the
// in-process loopback test (no raw-socket buffer overflow bursts) while still
// exercising KCP loss recovery.
//
// Output line: BENCH mb=<n> run=<i> seconds=<s> throughput_mb_s=<v> cpu_s=<c>
func TestThroughputBench(t *testing.T) {
	mbStr := os.Getenv("XU_BENCH_MB")
	if mbStr == "" {
		t.Skip("set XU_BENCH_MB to run the throughput benchmark")
	}
	mb, err := strconv.Atoi(mbStr)
	if err != nil || mb <= 0 {
		t.Fatalf("bad XU_BENCH_MB=%q", mbStr)
	}
	runs := 3
	if s := os.Getenv("XU_BENCH_RUNS"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			t.Fatalf("bad XU_BENCH_RUNS=%q", s)
		}
		runs = n
	}

	logger := log.New(io.Discard, "", 0)

	// Sink target on the server side: reads data, discards it and sends one
	// ack byte back per 256 KiB received.
	const blockSize = 256 << 10
	sinkLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sinkLn.Close()
	go func() {
		buf := make([]byte, 64<<10)
		for {
			c, err := sinkLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var unacked int64
				var ack [1]byte
				for {
					n, err := c.Read(buf)
					if n > 0 {
						unacked += int64(n)
						for unacked >= blockSize {
							if _, werr := c.Write(ack[:]); werr != nil {
								return
							}
							unacked -= blockSize
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	sinkAddr := sinkLn.Addr().(*net.TCPAddr)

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

	const fakePort = 34120
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := NewServer(ServerConfig{
		Listen:      "127.0.0.1",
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
	srv.AllowLocalTargets = true
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Run(ctx) }()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := probe.Addr().String()
	_ = probe.Close()

	cli, err := NewClient(ClientConfig{
		Server:      net.JoinHostPort("127.0.0.1", strconv.Itoa(fakePort)),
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

	select {
	case err := <-srvErr:
		if err != nil {
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

	// Wait for the tunnel to come up.
	deadline := time.Now().Add(25 * time.Second)
	for {
		c, err := socksConnect(socksAddr, sinkAddr)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("tunnel did not come up: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	total := int64(mb) << 20
	blocks := int(total / blockSize)
	chunk := make([]byte, blockSize)
	for i := range chunk {
		chunk[i] = byte(i * 31)
	}

	for run := 1; run <= runs; run++ {
		conn, err := socksConnect(socksAddr, sinkAddr)
		if err != nil {
			t.Fatalf("run %d: socks connect: %v", run, err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))

		var ru0, ru1 syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru0)
		start := time.Now()
		var ack [1]byte
		for b := 0; b < blocks; b++ {
			if _, err := conn.Write(chunk); err != nil {
				t.Fatalf("run %d block %d: write: %v", run, b, err)
			}
			if _, err := io.ReadFull(conn, ack[:]); err != nil {
				t.Fatalf("run %d block %d: read ack: %v", run, b, err)
			}
		}
		elapsed := time.Since(start)
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru1)
		cpu := float64((ru1.Utime.Sec-ru0.Utime.Sec)+(ru1.Stime.Sec-ru0.Stime.Sec)) +
			float64((ru1.Utime.Usec-ru0.Utime.Usec)+(ru1.Stime.Usec-ru0.Stime.Usec))/1e6
		_ = conn.Close()
		fmt.Printf("BENCH mb=%d run=%d seconds=%.2f throughput_mb_s=%.2f cpu_s=%.2f\n",
			mb, run, elapsed.Seconds(), float64(total)/elapsed.Seconds()/1e6, cpu)
		time.Sleep(2 * time.Second)
	}

	cancel()
	select {
	case <-cliErr:
	case <-time.After(10 * time.Second):
		t.Error("client did not stop")
	}
	select {
	case <-srvErr:
	case <-time.After(10 * time.Second):
		t.Error("server did not stop")
	}
}