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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBulkDownloadSeekNewConnection covers the "video seek stalls the tunnel"
// regression with a continuous-seek soak: for at least 2 minutes it repeatedly
// opens several bulk download streams, lets them pull data, closes all of them
// (browser seek / stream cancel) and immediately opens a fresh batch plus a
// small request connection. Every new SOCKS5 connection must complete within
// 3 seconds. The client uses the default session pool (4 independent
// FakeTCP+KCP+smux sessions; override with XU_STALL_POOL=1..8).
//
// Run the netem-shaped version inside an isolated netns (FakeTCP port 34131):
//
//	tc qdisc add dev lo root handle 1: prio bands 3
//	tc qdisc add dev lo parent 1:3 handle 30: netem limit 100000 delay 100ms loss 5% rate 20mbit
//	tc filter add dev lo parent 1: protocol ip prio 1 u32 match ip dport 34131 0xffff flowid 1:3
//	tc filter add dev lo parent 1: protocol ip prio 2 u32 match ip sport 34131 0xffff flowid 1:3
//	./tunnel.test -test.run TestBulkDownloadSeekNewConnection -test.v -test.timeout 300s
//
// Without netem it still runs as a loopback soak. Tunables via env:
// XU_STALL_SECONDS (default 120), XU_STALL_STREAMS (4), XU_STALL_ROUND_MS
// (2000), XU_STALL_POOL (4), XU_STALL_TX_RATE, XU_STALL_CLIENT_TX_RATE,
// XU_STALL_TARGET_KBPS, XU_STALL_FEC_DATA, XU_STALL_FEC_PARITY,
// XU_STALL_WINDOW, XU_STALL_SENDWIN, XU_STALL_RECVWIN.
func TestBulkDownloadSeekNewConnection(t *testing.T) {
	nStreams := envInt("XU_STALL_STREAMS", 4)
	durationSec := envInt("XU_STALL_SECONDS", 120)
	roundMs := envInt("XU_STALL_ROUND_MS", 2000)
	poolSize := envInt("XU_STALL_POOL", DefaultSessionPool)
	serverTxRate := envInt("XU_STALL_TX_RATE", 0)
	clientTxRate := envInt("XU_STALL_CLIENT_TX_RATE", 0)
	targetRate := int64(envInt("XU_STALL_TARGET_KBPS", 0)) * 1000 / 8
	feat := envInt("XU_STALL_FEC_DATA", DefaultFECData)
	fecp := envInt("XU_STALL_FEC_PARITY", DefaultFECParity)
	window := envInt("XU_STALL_WINDOW", DefaultKCPWindow)
	sendWin := envInt("XU_STALL_SENDWIN", 0)
	recvWin := envInt("XU_STALL_RECVWIN", 0)
	if durationSec < 1 {
		durationSec = 1
	}
	if roundMs < 200 {
		roundMs = 200
	}

	logger := log.New(testLogger{t}, "", log.Lmicroseconds)
	bt := startBulkTarget(t, targetRate)

	// A zero-traffic target used only to measure new-connection setup latency
	// (like a paused video stream or an API request).
	smallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smallLn.Close()
	go func() {
		for {
			c, err := smallLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}(c)
		}
	}()
	smallAddr := smallLn.Addr().(*net.TCPAddr)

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

	const fakePort = 34131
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
		KCPWindow:     window,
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
		TxRateKBps:    clientTxRate,
		SessionPool:   poolSize,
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
	case <-time.After(500 * time.Millisecond):
	}

	// Wait for at least one pool session and record a baseline new connection.
	var baseLat time.Duration
	deadline := time.Now().Add(25 * time.Second)
	for {
		c, lat, err := socksConnectDeadline(socksAddr, smallAddr, 20*time.Second)
		if err == nil {
			baseLat = lat
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("tunnel did not come up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	// Give the rest of the pool a moment to finish its handshakes.
	waitUntil := time.Now().Add(5 * time.Second)
	for cli.healthySessionCount() < poolSize && time.Now().Before(waitUntil) {
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("tunnel up: baseline_new_conn=%s pool=%d healthy=%d send_win=%d recv_win=%d fec=%d/%d server_tx_rate=%d client_tx_rate=%d",
		baseLat.Round(time.Millisecond), poolSize, cli.healthySessionCount(),
		cli.cfg.KCPSendWindow, cli.cfg.KCPRecvWindow, feat, fecp, serverTxRate, clientTxRate)

	// 1s monitor of what is flowing through the tunnel.
	monStop := make(chan struct{})
	var monWG sync.WaitGroup
	var lastRx uint64
	var lastSnmp kcpSnmp
	var lastBytes atomic.Int64
	monWG.Add(1)
	start := time.Now()
	go func() {
		defer monWG.Done()
		tk := time.NewTicker(time.Second)
		defer tk.Stop()
		for {
			select {
			case <-monStop:
				return
			case <-tk.C:
				var rx, tx, dropped uint64
				if cli != nil {
					rx, tx, dropped = cli.rawTotals()
				}
				sn := readKCPSnmp()
				t.Logf("t=%.1fs client_rx_total=%d rx_delta=%d client_tx_total=%d rx_dropped=%d round_bytes_total=%d | kcp retrans_delta=%d lost_delta=%d fec_rec_delta=%d out_delta=%d in_delta=%d | pool_healthy=%d/%d",
					time.Since(start).Seconds(), rx, int64(rx-lastRx), tx, dropped, lastBytes.Load(),
					sn.RetransSegs-lastSnmp.RetransSegs, sn.LostSegs-lastSnmp.LostSegs,
					sn.FECRecovered-lastSnmp.FECRecovered, sn.OutSegs-lastSnmp.OutSegs, sn.InSegs-lastSnmp.InSegs,
					cli.healthySessionCount(), len(cli.slots))
				lastRx = rx
				lastSnmp = sn
			}
		}
	}()

	type attempt struct {
		c   net.Conn
		lat time.Duration
		err error
	}
	deadlineAt := start.Add(time.Duration(durationSec) * time.Second)
	rounds, totalConns, failures, failedRounds := 0, 0, 0, 0
	var maxConnLat time.Duration
	var totalBytes atomic.Int64
	var sumLat time.Duration
	worstRound := 0

	for round := 1; time.Since(start) < time.Duration(durationSec)*time.Second; round++ {
		rounds = round
		rStart := time.Now()

		// Open nStreams bulk streams + 1 small request connection concurrently.
		atts := make([]attempt, nStreams+1)
		var wg sync.WaitGroup
		for i := 0; i < len(atts); i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				target := bt.addr
				if i == nStreams {
					target = smallAddr
				}
				c, lat, err := socksConnectDeadline(socksAddr, target, 5*time.Second)
				atts[i] = attempt{c: c, lat: lat, err: err}
			}(i)
		}
		wg.Wait()

		// Start readers for successful bulk connections; close the small one.
		var readers sync.WaitGroup
		var roundBytes atomic.Int64
		for i, a := range atts {
			totalConns++
			if a.err != nil || a.lat > 3*time.Second {
				failures++
				if a.c != nil {
					_ = a.c.Close()
				}
				if a.err != nil {
					t.Logf("continuous seek round=%d conn=%d FAILED after %s: %v", round, i, a.lat.Round(time.Millisecond), a.err)
				} else {
					t.Logf("continuous seek round=%d conn=%d TOO SLOW: %s (>3s)", round, i, a.lat.Round(time.Millisecond))
				}
				continue
			}
			if a.lat > maxConnLat {
				maxConnLat = a.lat
				worstRound = round
			}
			sumLat += a.lat
			if i == nStreams {
				_ = a.c.Close()
				continue
			}
			readers.Add(1)
			go func(c net.Conn) {
				defer readers.Done()
				buf := make([]byte, 64<<10)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						roundBytes.Add(int64(n))
						totalBytes.Add(int64(n))
					}
					if err != nil {
						return
					}
				}
			}(a.c)
		}
		if failures > 0 {
			failedRounds++
		}
		// Let the streams pull data for roundMs, then cancel them all at once
		// (browser seek) and immediately loop to open the next batch.
		time.Sleep(time.Duration(roundMs) * time.Millisecond)
		endWait := time.Now().Add(2 * time.Second)
		for _, a := range atts {
			if a.c != nil {
				_ = a.c.Close()
			}
		}
		doneCh := make(chan struct{})
		go func() { readers.Wait(); close(doneCh) }()
		select {
		case <-doneCh:
		case <-time.After(time.Until(endWait)):
		}
		lastBytes.Store(totalBytes.Load())
		rb := roundBytes.Load()
		t.Logf("continuous seek round=%d elapsed=%s duration=%s new_conns=%d failures=%d max_connect_ms=%d round_mb=%.2f target_active=%d pool_healthy=%d/%d round_overhead=%s",
			round, time.Since(start).Round(time.Second), time.Since(rStart).Round(time.Millisecond), len(atts), failures,
			func() int64 {
				var m time.Duration
				for _, a := range atts {
					if a.lat > m {
						m = a.lat
					}
				}
				return m.Milliseconds()
			}(), float64(rb)/(1<<20), bt.active.Load(), cli.healthySessionCount(), len(cli.slots),
			(time.Since(rStart) - time.Duration(roundMs)*time.Millisecond).Round(time.Millisecond))
		if failedRounds >= 3 {
			t.Logf("continuous seek: aborting after %d failed rounds", failedRounds)
			break
		}
		if time.Now().After(deadlineAt) {
			break
		}
	}

	close(monStop)
	monWG.Wait()
	okConns := totalConns - failures
	avg := time.Duration(0)
	if okConns > 0 {
		avg = sumLat / time.Duration(okConns)
	}
	t.Logf("continuous seek summary: duration=%s rounds=%d connections=%d ok=%d failures=%d max_connect=%s (round %d) avg_connect=%s total_mb=%.2f target_active=%d pool_healthy=%d/%d",
		time.Since(start).Round(time.Second), rounds, totalConns, okConns, failures,
		maxConnLat.Round(time.Millisecond), worstRound, avg.Round(time.Millisecond),
		float64(totalBytes.Load())/(1<<20), bt.active.Load(), cli.healthySessionCount(), len(cli.slots))
	if failures > 0 {
		t.Errorf("%d new connection(s) failed or took >3s (max %s)", failures, maxConnLat.Round(time.Millisecond))
	}
	if time.Since(start) < time.Duration(durationSec)*time.Second-2*time.Second {
		t.Errorf("continuous seek ran only %s, want %ds", time.Since(start).Round(time.Second), durationSec)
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

type bulkTarget struct {
	addr   *net.TCPAddr
	active atomic.Int32
}

// startBulkTarget starts a local TCP server that writes continuous data to
// every accepted connection (optionally rate-limited per connection).
func startBulkTarget(t *testing.T, maxRateBytes int64) *bulkTarget {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bt := &bulkTarget{addr: ln.Addr().(*net.TCPAddr)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			bt.active.Add(1)
			go func(c net.Conn) {
				defer bt.active.Add(-1)
				defer c.Close()
				buf := make([]byte, 32<<10)
				for i := range buf {
					buf[i] = byte(i * 17)
				}
				start := time.Now()
				var sent int64
				for {
					if maxRateBytes > 0 {
						want := time.Duration(float64(sent) / float64(maxRateBytes) * float64(time.Second))
						if d := want - time.Since(start); d > 0 {
							time.Sleep(d)
						}
					}
					n, err := c.Write(buf)
					sent += int64(n)
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return bt
}

// socksConnectDeadline is like socksConnect but with a caller-chosen deadline
// and returns the measured time until the SOCKS5 reply arrives.
func socksConnectDeadline(socksAddr string, target *net.TCPAddr, timeout time.Duration) (net.Conn, time.Duration, error) {
	start := time.Now()
	c, err := net.DialTimeout("tcp", socksAddr, 2*time.Second)
	if err != nil {
		return nil, time.Since(start), err
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		_ = c.Close()
		return nil, time.Since(start), err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(c, greeting[:]); err != nil {
		_ = c.Close()
		return nil, time.Since(start), err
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
		return nil, time.Since(start), err
	}
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err != nil {
		_ = c.Close()
		return nil, time.Since(start), err
	}
	if rep[1] != 0 {
		_ = c.Close()
		return nil, time.Since(start), errors.New("socks5 reply code " + strconv.Itoa(int(rep[1])))
	}
	_ = c.SetDeadline(time.Time{})
	return c, time.Since(start), nil
}

func envInt(name string, def int) int {
	if s := os.Getenv(name); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
	}
	return def
}
