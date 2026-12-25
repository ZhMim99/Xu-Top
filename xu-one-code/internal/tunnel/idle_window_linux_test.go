package tunnel

import (
	"context"
	"crypto/x509"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// TestIdleStreamsDoNotSlowSingleDownload reproduces the browser case where
// idle long-lived connections occupy three pool sessions while a fourth
// session transfers one bulk download. All sessions must keep the full
// configured KCP send window: idle connections must not take part in any
// send-window sharing.
//
// Enable with XU_IDLE_SECONDS=5 (seconds per measurement run). Optional:
//
//	XU_IDLE_RUNS=3       runs per phase (median compared)
//	XU_IDLE_POOL=4       client session pool size
//	XU_IDLE_SENDWIN=1536 KCP send window for both ends
//	XU_IDLE_RECVWIN=4096 KCP recv window for both ends
//	XU_IDLE_IDLE_PER_SESSION=2 idle connections on each of sessions 0..2
func TestIdleStreamsDoNotSlowSingleDownload(t *testing.T) {
	if os.Getenv("XU_IDLE_SECONDS") == "" {
		t.Skip("set XU_IDLE_SECONDS to run the idle-connection throughput test")
	}
	seconds := envInt("XU_IDLE_SECONDS", 5)
	runs := envInt("XU_IDLE_RUNS", 3)
	pool := envInt("XU_IDLE_POOL", 4)
	sendWin := envInt("XU_IDLE_SENDWIN", 1536)
	recvWin := envInt("XU_IDLE_RECVWIN", 4096)
	idlePerSession := envInt("XU_IDLE_IDLE_PER_SESSION", 2)
	if pool < 4 {
		t.Fatalf("XU_IDLE_POOL=%d, need at least 4", pool)
	}

	bulk := startBulkTarget(t, 0)
	socksAddr, cli, stop := startIdleTestTunnel(t, 34141, 0, 0, sendWin, recvWin, pool, bulk.addr) // probe target = bulk
	defer stop()

	// Wait for the whole pool to finish handshakes.
	deadline := time.Now().Add(10 * time.Second)
	for cli.healthySessionCount() < pool && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if cli.healthySessionCount() < pool {
		t.Fatalf("only %d/%d sessions healthy", cli.healthySessionCount(), pool)
	}

	// Warm up.
	_, _ = measureIdleDownload(t, socksAddr, bulk.addr, 1)
	time.Sleep(500 * time.Millisecond)

	base := make([]float64, 0, runs)
	for i := 0; i < runs; i++ {
		mbps, failed := measureIdleDownload(t, socksAddr, bulk.addr, seconds)
		if failed {
			t.Fatalf("baseline run %d interrupted", i+1)
		}
		base = append(base, mbps)
		t.Logf("IDLE baseline run=%d mbps=%.2f", i, mbps)
		time.Sleep(500 * time.Millisecond)
	}

	// Idle target: accepts and holds connections without sending any bytes.
	idleLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer idleLn.Close()
	go func() {
		for {
			c, err := idleLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}(c)
		}
	}()
	idleAddr := idleLn.Addr().(*net.TCPAddr)

	// Hang idle smux streams on sessions 0..2 (not via SOCKS so placement is
	// deterministic). Bump active like openPoolStream does for real streams.
	type idleRef struct {
		cs *clientSession
		st *smux.Stream
	}
	var idles []idleRef
	var idleMu sync.Mutex
	for idx := 0; idx < 3; idx++ {
		cs := cli.slots[idx].get()
		if cs == nil || !cs.health() {
			t.Fatalf("session %d not healthy", idx)
		}
		for j := 0; j < idlePerSession; j++ {
			cs.active.Add(1)
			st, err := cs.d.sm.OpenStream()
			if err != nil {
				cs.active.Add(-1)
				t.Fatalf("open idle stream session[%d]: %v", idx, err)
			}
			_ = st.SetDeadline(time.Now().Add(10 * time.Second))
			if err := WriteRequest(st, AtypIPv4, idleAddr.IP.To4(), uint16(idleAddr.Port)); err != nil {
				_ = st.Close()
				cs.active.Add(-1)
				t.Fatalf("write idle request: %v", err)
			}
			var rep [1]byte
			if _, err := io.ReadFull(st, rep[:]); err != nil || rep[0] != ReplyOK {
				_ = st.Close()
				cs.active.Add(-1)
				t.Fatalf("idle stream reply err=%v code=%d", err, rep[0])
			}
			_ = st.SetDeadline(time.Time{})
			idles = append(idles, idleRef{cs: cs, st: st})
		}
	}
	defer func() {
		idleMu.Lock()
		for _, ref := range idles {
			_ = ref.st.Close()
			ref.cs.active.Add(-1)
		}
		idleMu.Unlock()
	}()

	snaps := cli.poolSnapshots()
	for i := 0; i < 3; i++ {
		if snaps[i].Active != idlePerSession {
			t.Fatalf("session[%d] active=%d, want %d idle streams", i, snaps[i].Active, idlePerSession)
		}
	}
	if snaps[3].Active != 0 {
		t.Fatalf("session[3] active=%d before download, want 0", snaps[3].Active)
	}

	withIdle := make([]float64, 0, runs)
	for i := 0; i < runs; i++ {
		mbps, failed := measureIdleDownload(t, socksAddr, bulk.addr, seconds)
		if failed {
			t.Fatalf("idle run %d interrupted", i+1)
		}
		withIdle = append(withIdle, mbps)
		t.Logf("IDLE with_idle run=%d mbps=%.2f pool=%v", i, mbps, snapActive(cli.poolSnapshots()))
		time.Sleep(500 * time.Millisecond)
	}

	baseMed := medianFloat(base)
	idleMed := medianFloat(withIdle)
	ratio := idleMed / baseMed
	t.Logf("IDLE RESULT send_win=%d pool=%d idle=%d baseline_median=%.2f Mbps idle_median=%.2f Mbps ratio=%.1f%%",
		sendWin, pool, 3*idlePerSession, baseMed, idleMed, ratio*100)
	if ratio < 0.90 {
		t.Fatalf("single-stream throughput with idle connections %.2f Mbps is %.1f%% of baseline %.2f Mbps, want >= 90%%",
			idleMed, ratio*100, baseMed)
	}
}

// TestSharedServerRateLimit verifies the server's tx_rate_kbps is enforced by
// one token bucket shared by all pool sessions of a client: four concurrent
// downloads must stay near the configured rate instead of multiplying it by 4.
//
// Enable with XU_RATE_SECONDS=4. Optional XU_RATE_KBPS=20000.
func TestSharedServerRateLimit(t *testing.T) {
	if os.Getenv("XU_RATE_SECONDS") == "" {
		t.Skip("set XU_RATE_SECONDS to run the shared rate-limit test")
	}
	seconds := envInt("XU_RATE_SECONDS", 4)
	rateKbps := envInt("XU_RATE_KBPS", 20000)
	pool := envInt("XU_RATE_POOL", 4)
	// For a rate-limited low-RTT test link, keep the per-session window small:
	// a huge window would let KCP queue seconds of data into the pacer, and
	// without congestion control KCP would retransmit behind that queue.
	sendWin := envInt("XU_RATE_SENDWIN", 128)
	bulk := startBulkTarget(t, 0)
	socksAddr, cli, stop := startIdleTestTunnel(t, 34142, rateKbps, 0, sendWin, 4096, pool, bulk.addr)
	defer stop()

	time.Sleep(1 * time.Second)
	_, _ = measureIdleDownload(t, socksAddr, bulk.addr, 1)
	// Let KCP windows and the FakeTCP pacing queue from the warm-up stream
	// drain completely; otherwise its already-queued bytes are charged to the
	// bucket during the first measurement.
	time.Sleep(3 * time.Second)

	rx0, _, _ := cli.rawTotals()
	singleStart := time.Now()
	single, failed := measureIdleDownload(t, socksAddr, bulk.addr, seconds)
	singleElapsed := time.Since(singleStart)
	rx1, _, _ := cli.rawTotals()
	rawSingle := float64(rx1-rx0) * 8 / singleElapsed.Seconds() / 1e6
	if failed {
		t.Fatal("single-stream download interrupted")
	}
	conns := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		c, _, err := socksConnectDeadline(socksAddr, bulk.addr, 20*time.Second)
		if err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	start := time.Now()
	rx2, _, _ := cli.rawTotals()
	end := start.Add(time.Duration(seconds) * time.Second)
	var wg sync.WaitGroup
	var total int64
	var mu sync.Mutex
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
	for _, c := range conns {
		_ = c.Close()
	}
	four := float64(total) * 8 / elapsed.Seconds() / 1e6
	rx3, _, _ := cli.rawTotals()
	rawFour := float64(rx3-rx2) * 8 / elapsed.Seconds() / 1e6
	limitMbps := float64(rateKbps) / 1000
	t.Logf("RATE RESULT configured=%.1f Mbps single=%.2f Mbps (fakeTCP payload rx=%.2f Mbps) four_concurrent=%.2f Mbps (fakeTCP payload rx=%.2f Mbps)",
		limitMbps, single, rawSingle, four, rawFour)
	// Payload throughput is below wire rate because KCP/AEAD/FEC/IP+TCP headers
	// are charged against the bucket, and at a low manual rate KCP can
	// spuriously retransmit segments still waiting in the pacing queue. The
	// key invariant here is that 4 concurrent sessions share one bucket: they
	// must not exceed ~1x the configured limit (a per-session bucket gives ~4x)
	// and the bucket must still be substantially utilised.
	if four > limitMbps*1.25 {
		t.Fatalf("4-concurrent total %.2f Mbps exceeds shared limit %.1f Mbps", four, limitMbps)
	}
	if four < limitMbps*0.30 {
		t.Fatalf("4-concurrent total %.2f Mbps is unexpectedly far below shared limit %.1f Mbps", four, limitMbps)
	}
}

func startIdleTestTunnel(t *testing.T, fakePort, serverTxRate, clientTxRate, sendWin, recvWin, pool int, probeTarget *net.TCPAddr) (string, *Client, func()) {
	t.Helper()
	logger := log.New(io.Discard, "", 0)
	if os.Getenv("XU_RATE_DEBUG") != "" {
		logger = log.New(os.Stdout, "[stats] ", log.Ltime)
	}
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
	srv, err := NewServer(ServerConfig{
		Listen:        "127.0.0.1",
		Port:          fakePort,
		CertFile:      filepath.Join(dir, "server.crt"),
		KeyFile:       filepath.Join(dir, "server.key"),
		ClientPin:     cPin,
		MTU:           DefaultMTU,
		MaxSessions:   32,
		FECData:       DefaultFECData,
		FECParity:     DefaultFECParity,
		KCPSendWindow: sendWin,
		KCPRecvWindow: recvWin,
		TxRateKBps:    serverTxRate,
		PSK:           testPSK,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv.AllowLocalTargets = true
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Run(ctx) }()
	select {
	case err := <-srvErr:
		if err != nil {
			cancel()
			t.Skipf("cannot open raw socket in this environment: %v", err)
		}
		t.Fatal("server stopped unexpectedly")
	case <-time.After(300 * time.Millisecond):
	}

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
		FECData:       DefaultFECData,
		FECParity:     DefaultFECParity,
		KCPSendWindow: sendWin,
		KCPRecvWindow: recvWin,
		TxRateKBps:    clientTxRate,
		SessionPool:   pool,
		PSK:           testPSK,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	cliErr := make(chan error, 1)
	go func() { cliErr <- cli.Run(ctx) }()

	// Wait until SOCKS accepts and a first stream to the probe target works.
	deadline := time.Now().Add(20 * time.Second)
	for {
		c, _, err := socksConnectDeadline(socksAddr, probeTarget, 5*time.Second)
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
	return socksAddr, cli, func() {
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
}

func measureIdleDownload(t *testing.T, socksAddr string, target *net.TCPAddr, seconds int) (float64, bool) {
	t.Helper()
	c, _, err := socksConnectDeadline(socksAddr, target, 20*time.Second)
	if err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	defer c.Close()
	end := time.Now().Add(time.Duration(seconds) * time.Second)
	_ = c.SetReadDeadline(end)
	buf := make([]byte, 256<<10)
	var total int64
	start := time.Now()
	failed := false
	for {
		n, err := c.Read(buf)
		total += int64(n)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() && time.Now().After(end.Add(-100*time.Millisecond)) {
				break
			}
			failed = true
			break
		}
		if time.Now().After(end) {
			break
		}
	}
	elapsed := time.Since(start)
	return float64(total) * 8 / elapsed.Seconds() / 1e6, failed
}

func medianFloat(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func snapActive(snaps []poolSessionSnapshot) []int {
	out := make([]int, len(snaps))
	for i, s := range snaps {
		out[i] = s.Active
	}
	return out
}
