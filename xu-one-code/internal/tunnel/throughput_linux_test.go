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
	"testing"
	"time"
)

// TestThroughputDownload measures sustained server->client (downlink) through
// the whole stack: SOCKS5 -> smux -> TLS 1.3 -> KCP (FEC + AEAD) -> FakeTCP.
// Unlike TestThroughputBench it is not credit-limited; the bottleneck should be
// the emulated link (netem) installed by the caller, making it suitable for
// comparing Xu-One versions on the same RTT/loss/bandwidth profile.
//
//	XU_TP_SECONDS=8 XU_TP_RUNS=3 XU_TP_SENDWIN=1024 XU_TP_RECVWIN=4096 \
//	  ./tunnel.test -test.run TestThroughputDownload -test.v
//
// Output: TP run=<i> seconds=<s> mb=<m> mbps=<v> retrans=<r> lost=<l> fec_rec=<f>
// Optional env: XU_TP_WARMUP=1 (run one discarded warmup), XU_TP_FEC_DATA,
// XU_TP_FEC_PARITY, XU_TP_WINDOW, XU_TP_SENDWIN, XU_TP_RECVWIN.
func TestThroughputDownload(t *testing.T) {
	secStr := os.Getenv("XU_TP_SECONDS")
	if secStr == "" {
		t.Skip("set XU_TP_SECONDS to run the throughput benchmark")
	}
	seconds, err := strconv.Atoi(secStr)
	if err != nil || seconds <= 0 {
		t.Fatalf("bad XU_TP_SECONDS=%q", secStr)
	}
	runs := envInt("XU_TP_RUNS", 3)
	warmup := envInt("XU_TP_WARMUP", 1)
	window := envInt("XU_TP_WINDOW", 0)
	sendWin := envInt("XU_TP_SENDWIN", 0)
	recvWin := envInt("XU_TP_RECVWIN", 0)
	feat := envInt("XU_TP_FEC_DATA", DefaultFECData)
	fecp := envInt("XU_TP_FEC_PARITY", DefaultFECParity)

	logOut := io.Writer(io.Discard)
	if os.Getenv("XU_TP_LOG") != "" {
		logOut = os.Stderr
	}
	logger := log.New(logOut, "", log.LstdFlags)

	// Bulk source target on the server side: writes forever as fast as the
	// tunnel drains it.
	bulkLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer bulkLn.Close()
	go func() {
		buf := make([]byte, 64<<10)
		for i := range buf {
			buf[i] = byte(i * 13)
		}
		for {
			c, err := bulkLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	bulkAddr := bulkLn.Addr().(*net.TCPAddr)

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

	const fakePort = 34121
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := NewServer(ServerConfig{
		Listen:        "127.0.0.1",
		Port:          fakePort,
		CertFile:      filepath.Join(dir, "server.crt"),
		KeyFile:       filepath.Join(dir, "server.key"),
		ClientPin:     cPin,
		MTU:           DefaultMTU,
		MaxSessions:   4,
		FECData:       feat,
		FECParity:     fecp,
		KCPWindow:     window,
		KCPSendWindow: sendWin,
		KCPRecvWindow: recvWin,
		PSK:           testPSK,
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
		Server:        net.JoinHostPort("127.0.0.1", strconv.Itoa(fakePort)),
		CertPin:       sPin,
		ClientCert:    string(cCert),
		ClientKey:     string(cKey),
		SocksListen:   socksAddr,
		MTU:           DefaultMTU,
		FECData:       feat,
		FECParity:     fecp,
		KCPWindow:     window,
		KCPSendWindow: sendWin,
		KCPRecvWindow: recvWin,
		PSK:           testPSK,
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
		c, _, err := socksConnectDeadline(socksAddr, bulkAddr, 20*time.Second)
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

	runOnce := func(label string) {
		conn, _, err := socksConnectDeadline(socksAddr, bulkAddr, 20*time.Second)
		if err != nil {
			t.Fatalf("%s: socks connect: %v", label, err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(time.Duration(seconds)*time.Second + 15*time.Second))
		buf := make([]byte, 256<<10)
		start := time.Now()
		var total int64
		sn0 := readKCPSnmp()
		for {
			if time.Since(start) >= time.Duration(seconds)*time.Second {
				break
			}
			n, err := conn.Read(buf)
			total += int64(n)
			if err != nil {
				t.Fatalf("%s: read after %d bytes: %v", label, total, err)
			}
		}
		elapsed := time.Since(start)
		sn1 := readKCPSnmp()
		mbps := float64(total) * 8 / elapsed.Seconds() / 1e6
		fmt.Printf("TP %s seconds=%.2f mb=%.2f mbps=%.2f retrans=%d lost=%d fec_rec=%d\n",
			label, elapsed.Seconds(), float64(total)/1e6, mbps,
			sn1.RetransSegs-sn0.RetransSegs, sn1.LostSegs-sn0.LostSegs,
			sn1.FECRecovered-sn0.FECRecovered)
	}
	for i := 0; i < warmup; i++ {
		runOnce("warmup")
		time.Sleep(2 * time.Second)
	}
	for run := 1; run <= runs; run++ {
		runOnce(fmt.Sprintf("run=%d", run))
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

