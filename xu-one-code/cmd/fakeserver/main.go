// fakeserver is the stage-1 FakeTCP test peer for the server side.
// It listens on a raw ip4:tcp socket (Linux only, root or CAP_NET_RAW) and
// echoes every received datagram back to its sender. There is NO authentication
// and NO encryption: use it only for short tests, and firewall port 4000 to the
// client IP while testing.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

func main() {
	listenIP := flag.String("listen", "", "IPv4 address configured on this NIC, e.g. 203.0.113.10 (required; never 0.0.0.0)")
	port := flag.Int("port", 4000, "fake TCP port to listen on")
	statsEvery := flag.Duration("stats", 5*time.Second, "statistics print interval")
	maxEcho := flag.Int("max-echo", faketcp.MaxPayload, "drop and count payloads larger than this")
	flag.Parse()

	ip := net.ParseIP(*listenIP)
	if ip == nil || ip.To4() == nil {
		fmt.Fprintln(os.Stderr, "error: -listen must be a local IPv4 address, e.g. -listen 203.0.113.10 (see: ip -4 addr)")
		os.Exit(2)
	}
	if *port <= 0 || *port > 65535 || *statsEvery <= 0 || *maxEcho <= 0 {
		fmt.Fprintln(os.Stderr, "error: invalid -port, -stats or -max-echo")
		os.Exit(2)
	}

	conn, err := faketcp.Listen(ip, *port)
	if err != nil {
		log.Fatalf("listen on %s:%d failed: %v", ip, *port, err)
	}
	defer conn.Close()
	log.Printf("fakeserver listening on %s (raw ip4:tcp, echo mode, NO auth, NO encryption)", conn.LocalAddr())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("signal received, closing listener")
		conn.Close()
	}()

	var echoed, echoFail, tooBig atomic.Uint64

	// Statistics printer.
	go func() {
		t := time.NewTicker(*statsEvery)
		defer t.Stop()
		var lastEcho, lastFail uint64
		for range t.C {
			s := conn.Stats()
			e, f := echoed.Load(), echoFail.Load()
			fmt.Printf("stats peers=%d rx_seg=%d rx_bytes=%d tx_seg=%d tx_bytes=%d drop=%d bad=%d rst=%d tx_err=%d syn_ok=%d syn_rej=%d echoed=%d(+%d) echo_fail=%d(+%d) too_big=%d\n",
				s.Peers, s.RxSegments, s.RxBytes, s.TxSegments, s.TxBytes, s.RxDropped, s.RxBad, s.RxRST, s.TxErrors, s.SynOK, s.SynRejected,
				e, e-lastEcho, f, f-lastFail, tooBig.Load())
			lastEcho, lastFail = e, f
		}
	}()

	seenMu := sync.Mutex{}
	seen := make(map[string]time.Time)

	buf := make([]byte, 65535)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				break
			}
			log.Printf("read error: %v", err)
			break
		}
		seenMu.Lock()
		if _, ok := seen[addr.String()]; !ok {
			seen[addr.String()] = time.Now()
			log.Printf("peer established: %s (peers with data so far: %d)", addr, len(seen))
		}
		seenMu.Unlock()

		if n > *maxEcho {
			tooBig.Add(1)
			continue
		}
		if _, err := conn.WriteTo(buf[:n], addr); err != nil {
			echoFail.Add(1)
			continue
		}
		echoed.Add(1)
	}

	s := conn.Stats()
	fmt.Printf("final peers=%d rx_seg=%d rx_bytes=%d tx_seg=%d tx_bytes=%d drop=%d bad=%d rst=%d tx_err=%d syn_ok=%d syn_rej=%d echoed=%d echo_fail=%d too_big=%d\n",
		s.Peers, s.RxSegments, s.RxBytes, s.TxSegments, s.TxBytes, s.RxDropped, s.RxBad, s.RxRST, s.TxErrors, s.SynOK, s.SynRejected,
		echoed.Load(), echoFail.Load(), tooBig.Load())
	fmt.Println("fakeserver stopped")
}
