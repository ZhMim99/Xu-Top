// fakeclient is the stage-1 FakeTCP test peer for the client side.
// It handshakes with fakeserver, sends numbered packets at a fixed rate,
// verifies every echoed payload and prints loss / RTT / silence statistics.
// There is NO authentication and NO encryption: use it only for short tests.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

const headerLen = 16 // 8-byte sequence number + 8-byte send timestamp (UnixNano)

type tracker struct {
	mu          sync.Mutex
	outstanding map[uint64]time.Time
	rtts        []time.Duration
	echoed      uint64
	dups        uint64
	corrupt     uint64
	ooo         uint64
	timedOut    uint64
	maxSeqSeen  uint64
	lastEcho    time.Time
	maxSilence  time.Duration
}

// expireLocked counts in-flight packets older than timeout as lost. mu must be held.
func (t *tracker) expireLocked(now time.Time, timeout time.Duration) {
	for seq, sentAt := range t.outstanding {
		if now.Sub(sentAt) > timeout {
			delete(t.outstanding, seq)
			t.timedOut++
		}
	}
}

func main() {
	os.Exit(run())
}

func run() int {
	server := flag.String("server", "", "server address host:port, e.g. 203.0.113.10:4000 (required)")
	rate := flag.Int("rate", 50, "packets sent per second")
	size := flag.Int("size", 200, "payload size in bytes (16-byte header + padding), 16..1200")
	duration := flag.Duration("duration", 10*time.Minute, "how long to run")
	timeout := flag.Duration("timeout", 3*time.Second, "an echo slower than this counts as lost")
	statsEvery := flag.Duration("stats", 5*time.Second, "statistics interval")
	flag.Parse()

	if *server == "" {
		fmt.Fprintln(os.Stderr, "error: -server host:port is required")
		return 2
	}
	if *rate <= 0 || *size < headerLen || *size > 1200 || *duration <= 0 || *timeout <= 0 || *statsEvery <= 0 {
		fmt.Fprintln(os.Stderr, "error: need -rate>0, 16<=-size<=1200, -duration>0, -timeout>0, -stats>0")
		return 2
	}
	raddr, err := net.ResolveUDPAddr("udp4", *server)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: resolve %q: %v\n", *server, err)
		return 2
	}

	t0 := time.Now()
	conn, err := faketcp.Dial(raddr)
	if err != nil {
		fmt.Printf("HANDSHAKE FAILED after %s: %v\n", time.Since(t0).Round(time.Millisecond), err)
		return 1
	}
	defer conn.Close()
	fmt.Printf("handshake ok in %s: local %s -> server %s\n", time.Since(t0).Round(time.Millisecond), conn.LocalAddr(), raddr)
	fmt.Printf("sending: rate=%d pps size=%d bytes duration=%s timeout=%s\n", *rate, *size, *duration, *timeout)

	tr := &tracker{outstanding: make(map[uint64]time.Time)}
	readErrCh := make(chan error, 1)

	// Reader: verifies echoes and records RTTs.
	go func() {
		buf := make([]byte, 65535)
		for {
			n, _, err := conn.ReadFrom(buf)
			if err != nil {
				readErrCh <- err
				return
			}
			p := buf[:n]
			now := time.Now()
			if n < headerLen || n != *size {
				tr.mu.Lock()
				tr.corrupt++
				tr.mu.Unlock()
				continue
			}
			seq := binary.BigEndian.Uint64(p[0:8])
			valid := true
			for i := headerLen; i < n; i++ {
				if p[i] != filler(seq, i) {
					valid = false
					break
				}
			}
			tr.mu.Lock()
			if !valid {
				tr.corrupt++
				tr.mu.Unlock()
				continue
			}
			sentAt, pending := tr.outstanding[seq]
			if !pending {
				tr.dups++ // duplicate or arrived after -timeout
				tr.mu.Unlock()
				continue
			}
			delete(tr.outstanding, seq)
			tr.echoed++
			tr.rtts = append(tr.rtts, now.Sub(sentAt))
			if seq < tr.maxSeqSeen {
				tr.ooo++
			} else {
				tr.maxSeqSeen = seq
			}
			if !tr.lastEcho.IsZero() {
				if gap := now.Sub(tr.lastEcho); gap > tr.maxSilence {
					tr.maxSilence = gap
				}
			}
			tr.lastEcho = now
			tr.mu.Unlock()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	payload := make([]byte, *size)
	interval := time.Second / time.Duration(*rate)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	sendTicker := time.NewTicker(interval)
	defer sendTicker.Stop()
	statTicker := time.NewTicker(*statsEvery)
	defer statTicker.Stop()

	start := time.Now()
	end := start.Add(*duration)
	var sent uint64
	var lastEchoCount, lastBytes, lastTxBytes uint64
	var windows, stallWindows int
	var interrupted bool
	var ioErr error
	stopReason := "duration reached"

loop:
	for {
		select {
		case <-sigCh:
			interrupted = true
			stopReason = "interrupted by user"
			break loop
		case err := <-readErrCh:
			ioErr = fmt.Errorf("read: %w", err)
			stopReason = "read error"
			break loop
		case now := <-sendTicker.C:
			if now.After(end) {
				break loop
			}
			binary.BigEndian.PutUint64(payload[0:8], sent)
			binary.BigEndian.PutUint64(payload[8:16], uint64(now.UnixNano()))
			for i := headerLen; i < len(payload); i++ {
				payload[i] = filler(sent, i)
			}
			// Register as in-flight BEFORE sending: on a fast path the echo can
			// be read by the reader goroutine before WriteTo returns.
			sendAt := time.Now()
			tr.mu.Lock()
			tr.outstanding[sent] = sendAt
			tr.mu.Unlock()
			if _, err := conn.WriteTo(payload, raddr); err != nil {
				tr.mu.Lock()
				delete(tr.outstanding, sent)
				tr.mu.Unlock()
				ioErr = fmt.Errorf("write (seq %d): %w", sent, err)
				stopReason = "write error"
				break loop
			}
			sent++
		case now := <-statTicker.C:
			tr.mu.Lock()
			tr.expireLocked(now, *timeout)
			echoed := tr.echoed
			dups := tr.dups
			corrupt := tr.corrupt
			ooo := tr.ooo
			inflight := uint64(len(tr.outstanding))
			rtts := tr.rtts
			tr.mu.Unlock()
			st := conn.Stats()
			windows++
			deltaEcho := echoed - lastEchoCount
			if deltaEcho == 0 {
				stallWindows++
			}
			deltaRx := st.RxBytes - lastBytes
			deltaTx := st.TxBytes - lastTxBytes
			lastEchoCount, lastBytes, lastTxBytes = echoed, st.RxBytes, st.TxBytes
			elapsed := now.Sub(start).Seconds()
			win := statsEvery.Seconds()
			loss := sent - echoed - inflight
			lossPct := 0.0
			if sent > 0 {
				lossPct = float64(loss) / float64(sent) * 100
			}
			var winAvg, winMax time.Duration
			if int(deltaEcho) <= len(rtts) && deltaEcho > 0 {
				winRTTs := rtts[len(rtts)-int(deltaEcho):]
				winAvg, winMax = avgOf(winRTTs), maxOf(winRTTs)
			}
			fmt.Printf("[%6.1fs] sent=%d echo=%d loss=%d(%.2f%%) inflight=%d dup=%d corrupt=%d ooo=%d rtt_win_avg=%s rtt_win_max=%s tx=%.1fKB/s rx=%.1fKB/s\n",
				elapsed, sent, echoed, loss, lossPct, inflight, dups, corrupt, ooo,
				winAvg.Round(10*time.Microsecond), winMax.Round(10*time.Microsecond),
				float64(deltaTx)/win/1024, float64(deltaRx)/win/1024)
		}
	}

	// Final bookkeeping and summary.
	now := time.Now()
	tr.mu.Lock()
	tr.expireLocked(now, *timeout)
	echoed := tr.echoed
	dups := tr.dups
	corrupt := tr.corrupt
	ooo := tr.ooo
	timedOut := tr.timedOut
	inflight := uint64(len(tr.outstanding))
	rtts := append([]time.Duration(nil), tr.rtts...)
	maxSilence := tr.maxSilence
	tr.mu.Unlock()

	elapsed := now.Sub(start)
	cs := conn.Stats()
	totalLost := sent - echoed
	lossPct := 0.0
	if sent > 0 {
		lossPct = float64(totalLost) / float64(sent) * 100
	}

	fmt.Println("==== summary ====")
	fmt.Printf("stop_reason=%s elapsed=%.1fs\n", stopReason, elapsed.Seconds())
	fmt.Printf("packets_sent=%d packets_echoed=%d lost=%d (%.2f%%) timed_out_waiting=%d still_in_flight=%d dup=%d corrupt=%d out_of_order=%d\n",
		sent, echoed, totalLost, lossPct, timedOut, inflight, dups, corrupt, ooo)
	fmt.Printf("bytes: tx=%d (%.1f KB/s) rx=%d (%.1f KB/s)\n",
		cs.TxBytes, float64(cs.TxBytes)/elapsed.Seconds()/1024, cs.RxBytes, float64(cs.RxBytes)/elapsed.Seconds()/1024)
	fmt.Printf("segments: tx=%d rx=%d rx_rst_ignored=%d rx_dropped=%d tx_errors=%d\n",
		cs.TxSegments, cs.RxSegments, cs.RxRST, cs.RxDropped, cs.TxErrors)
	if len(rtts) > 0 {
		sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
		var sum time.Duration
		for _, d := range rtts {
			sum += d
		}
		fmt.Printf("rtt: min=%s avg=%s p50=%s p95=%s p99=%s max=%s (n=%d)\n",
			rtts[0].Round(10*time.Microsecond), (sum / time.Duration(len(rtts))).Round(10*time.Microsecond),
			pct(rtts, 50), pct(rtts, 95), pct(rtts, 99), rtts[len(rtts)-1].Round(10*time.Microsecond), len(rtts))
	} else {
		fmt.Println("rtt: no echoes received")
	}
	fmt.Printf("max_silence_between_echoes=%s stats_windows=%d windows_without_echo=%d\n", maxSilence.Round(time.Millisecond), windows, stallWindows)

	// dup counts echoes that arrived after -timeout (late) or twice; it is
	// reported but does not fail the run by itself, because a slow echo is a
	// latency symptom, not a data integrity problem. corrupt does fail it.
	pass := !interrupted && ioErr == nil && echoed > 0 && corrupt == 0 && stallWindows == 0 && sent > 0
	if pass {
		fmt.Println("verdict: PASS")
	} else {
		fmt.Println("verdict: FAIL")
	}
	if ioErr != nil {
		fmt.Printf("io_error=%v\n", ioErr)
	}
	if pass {
		return 0
	}
	return 1
}

// filler is the deterministic padding byte for payload offset i of packet seq.
func filler(seq uint64, i int) byte { return byte(seq*31 + uint64(i)) }

func pct(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := (len(sorted) - 1) * p / 100
	return sorted[idx].Round(10 * time.Microsecond)
}

func avgOf(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	var s time.Duration
	for _, x := range d {
		s += x
	}
	return s / time.Duration(len(d))
}

func maxOf(d []time.Duration) time.Duration {
	var m time.Duration
	for _, x := range d {
		if x > m {
			m = x
		}
	}
	return m
}
