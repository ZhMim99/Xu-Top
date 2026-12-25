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
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestConcurrentThroughputDownload verifies that aggregate throughput with
// multiple concurrent SOCKS5 downloads (1/4/8 streams) scales with the client
// session pool instead of being capped by the per-session window budget.
//
// Enable with XU_CONC_SECONDS=8 (per run). Optional:
//
//	XU_CONC_RUNS=5       runs per concurrency level (default 5)
//	XU_CONC_LEVELS=1,4,8 concurrency levels (default 1,4,8)
//	XU_CONC_SENDWIN=1536 client/server KCP send window override
func TestConcurrentThroughputDownload(t *testing.T) {
	secStr := os.Getenv("XU_CONC_SECONDS")
	if secStr == "" {
		t.Skip("set XU_CONC_SECONDS to run the concurrent throughput benchmark")
	}
	seconds, err := strconv.Atoi(secStr)
	if err != nil || seconds <= 0 {
		t.Fatalf("bad XU_CONC_SECONDS=%q", secStr)
	}
	runs := envInt("XU_CONC_RUNS", 5)
	levels := []int{1, 4, 8}
	if s := os.Getenv("XU_CONC_LEVELS"); s != "" {
		levels = nil
		for _, part := range strings.Split(s, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || n <= 0 || n > 8 {
				t.Fatalf("bad XU_CONC_LEVELS=%q", s)
			}
			levels = append(levels, n)
		}
	}
	sendWin := envInt("XU_CONC_SENDWIN", 0)
	recvWin := envInt("XU_CONC_RECVWIN", 0)
	feat := envInt("XU_CONC_FEC_DATA", DefaultFECData)
	fecp := envInt("XU_CONC_FEC_PARITY", DefaultFECParity)
	logger := log.New(io.Discard, "", 0)

	bulkTarget := startBulkTarget(t, 0)
	bulkAddr := bulkTarget.addr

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

	const fakePort = 34122
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := NewServer(ServerConfig{
		Listen:        "127.0.0.1",
		Port:          fakePort,
		CertFile:      filepath.Join(dir, "server.crt"),
		KeyFile:       filepath.Join(dir, "server.key"),
		ClientPin:     cPin,
		MTU:           DefaultMTU,
		MaxSessions:   32,
		FECData:       feat,
		FECParity:     fecp,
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

	measure := func(level int) (mbps float64, failed int, retrans uint64) {
		conns := make([]net.Conn, 0, level)
		for i := 0; i < level; i++ {
			c, _, err := socksConnectDeadline(socksAddr, bulkAddr, 20*time.Second)
			if err != nil {
				t.Fatalf("level=%d stream=%d socks connect: %v", level, i, err)
			}
			conns = append(conns, c)
		}
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		var total int64
		var mu sync.Mutex
		var wg sync.WaitGroup
		sn0 := readKCPSnmp()
		start := time.Now()
		end := start.Add(time.Duration(seconds) * time.Second)
		for _, c := range conns {
			_ = c.SetReadDeadline(end)
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				buf := make([]byte, 256<<10)
				var got int64
				for {
					n, err := c.Read(buf)
					got += int64(n)
					if err != nil {
						if ne, ok := err.(net.Error); ok && ne.Timeout() && time.Now().After(end.Add(-50*time.Millisecond)) {
							break
						}
						mu.Lock()
						failed++
						mu.Unlock()
						break
					}
				}
				mu.Lock()
				total += got
				mu.Unlock()
			}(c)
		}
		wg.Wait()
		elapsed := time.Since(start)
		sn1 := readKCPSnmp()
		return float64(total) * 8 / elapsed.Seconds() / 1e6, failed, sn1.RetransSegs - sn0.RetransSegs
	}

	// Warm up the tunnel before measuring.
	_, _, _ = measure(1)
	time.Sleep(1 * time.Second)

	results := make(map[int][]float64)
	for run := 1; run <= runs; run++ {
		for _, level := range levels {
			mbps, failed, retrans := measure(level)
			results[level] = append(results[level], mbps)
			fmt.Printf("CONC run=%d level=%d mbps=%.2f failed=%d retrans=%d\n", run, level, mbps, failed, retrans)
			if failed != 0 {
				t.Errorf("CONC run=%d level=%d had %d interrupted streams", run, level, failed)
			}
			time.Sleep(1500 * time.Millisecond)
		}
	}

	median := func(v []float64) float64 {
		if len(v) == 0 {
			return 0
		}
		s := append([]float64(nil), v...)
		sort.Float64s(s)
		return s[len(s)/2]
	}
	single := median(results[1])
	for _, level := range levels {
		if level == 1 {
			continue
		}
		m := median(results[level])
		ratio := 0.0
		if single > 0 {
			ratio = m / single
		}
		fmt.Printf("CONC SUMMARY level=%d median_mbps=%.2f vs_single=%.1f%%\n", level, m, ratio*100)
		if ratio < 0.90 {
			t.Errorf("concurrency level %d median %.2f Mbps is below 90%% of single-stream %.2f Mbps", level, m, single)
		}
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
