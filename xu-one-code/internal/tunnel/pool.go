package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

// sessionStallTimeout is how long a session with active streams and pending
// KCP send backlog (WaitSnd > 0) may make no application progress before it
// is considered stuck, removed from new-stream assignment and rebuilt.
const sessionStallTimeout = 8 * time.Second

// sessionStallWaitSnd is the pending-send threshold above which a session with
// no progress is treated as stalled. A session carrying an idle long-lived
// stream (e.g. a quiet WebSocket) has WaitSnd near zero and is left alone.
const sessionStallWaitSnd = 16

var errNoHealthySession = errors.New("no healthy tunnel session")

// dialedSession holds every layer of one fully established tunnel session.
type dialedSession struct {
	sm      *smux.Session
	ks      *kcp.UDPSession
	pc      *faketcp.PacketConn
	cleanup func()
}

// clientSession is one independent FakeTCP+KCP+TLS+smux session in the pool.
type clientSession struct {
	id    int
	owner *Client
	d     *dialedSession

	active       atomic.Int32 // streams currently assigned to this session
	assigned     atomic.Uint64
	lastProgress atomic.Int64 // unix nanos of last application byte / stream open
	unhealthy    atomic.Bool
	reason       atomic.Value // string
	closedOnce   sync.Once

	// Per-session control stream used to tell the server to cancel (close the
	// target of) a stream whose local SOCKS connection has gone away.
	ctrlOnce sync.Once
	ctrlMu   sync.Mutex
	ctrl     *smux.Stream
	ctrlErr  error
}

func newClientSession(id int, owner *Client, d *dialedSession) *clientSession {
	cs := &clientSession{id: id, owner: owner, d: d}
	cs.reason.Store("")
	cs.touch()
	return cs
}

func (cs *clientSession) touch() {
	cs.lastProgress.Store(time.Now().UnixNano())
}

func (cs *clientSession) health() bool {
	return cs != nil && cs.d != nil && cs.d.sm != nil && !cs.unhealthy.Load() && !cs.d.sm.IsClosed()
}

func (cs *clientSession) markUnhealthy(reason string) {
	if cs == nil {
		return
	}
	if cs.unhealthy.CompareAndSwap(false, true) {
		cs.reason.Store(reason)
		_ = cs.d.sm.Close()
	}
}

func (cs *clientSession) reasonString(fallback string) string {
	if v, ok := cs.reason.Load().(string); ok && v != "" {
		return v
	}
	return fallback
}

func (cs *clientSession) close() {
	cs.closedOnce.Do(func() {
		if cs.d != nil && cs.d.cleanup != nil {
			cs.d.cleanup()
		}
	})
}

// ensureControl opens the session's control stream on first use and sends the
// ATYP=0 hello byte. The control stream only carries 4-byte cancel requests.
func (cs *clientSession) ensureControl() (*smux.Stream, error) {
	cs.ctrlOnce.Do(func() {
		if cs.d == nil || cs.d.sm == nil || cs.d.sm.IsClosed() {
			cs.ctrlErr = errNoHealthySession
			return
		}
		st, err := cs.d.sm.OpenStream()
		if err != nil {
			cs.ctrlErr = err
			return
		}
		_ = st.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := st.Write([]byte{0}); err != nil {
			_ = st.Close()
			cs.ctrlErr = err
			return
		}
		_ = st.SetWriteDeadline(time.Time{})
		cs.ctrl = st
	})
	return cs.ctrl, cs.ctrlErr
}

// cancelStream asks the server to stop the target connection behind streamID.
// It is sent on the per-session control stream so it is not queued behind bulk
// data on the cancelled stream's session send queue.
func (cs *clientSession) cancelStream(streamID uint32) {
	if cs == nil || cs.d == nil || cs.d.sm == nil || cs.d.sm.IsClosed() || cs.unhealthy.Load() {
		return
	}
	ctrl, err := cs.ensureControl()
	if err != nil || ctrl == nil {
		return
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], streamID)
	cs.ctrlMu.Lock()
	_ = ctrl.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, werr := ctrl.Write(buf[:])
	_ = ctrl.SetWriteDeadline(time.Time{})
	cs.ctrlMu.Unlock()
	if werr != nil {
		cs.markUnhealthy("control stream write: " + werr.Error())
	}
}

// sessionSlot owns one pool position and its reconnect loop.
type sessionSlot struct {
	id int

	mu  sync.RWMutex
	cur *clientSession
}

func (s *sessionSlot) get() *clientSession {
	s.mu.RLock()
	cs := s.cur
	s.mu.RUnlock()
	return cs
}

func (s *sessionSlot) set(cs *clientSession) {
	s.mu.Lock()
	s.cur = cs
	s.mu.Unlock()
}

func (s *sessionSlot) clear(cs *clientSession) {
	s.mu.Lock()
	if s.cur == cs {
		s.cur = nil
	}
	s.mu.Unlock()
}

func (c *Client) poolSize() int { return len(c.slots) }

// maintainPool starts one independent reconnect loop per pool slot.
func (c *Client) maintainPool(ctx context.Context) {
	for _, slot := range c.slots {
		go c.maintainSlot(ctx, slot)
	}
}

func (c *Client) maintainSlot(ctx context.Context, slot *sessionSlot) {
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		d, err := c.dialOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.logger.Printf("session[%d] connect failed: %v (retrying in %s)", slot.id, err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}
		cs := newClientSession(slot.id, c, d)
		slot.set(cs)
		c.logger.Printf("session[%d] up", slot.id)

		reason := c.watchSession(ctx, cs)

		slot.clear(cs)
		cs.markUnhealthy(reason)
		cs.close()
		if ctx.Err() != nil {
			return
		}
		c.logger.Printf("session[%d] closed (%s): rebuilding", slot.id, reason)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// watchSession blocks until the session dies, is marked unhealthy or ctx ends,
// and returns a human-readable reason.
func (c *Client) watchSession(ctx context.Context, cs *clientSession) string {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	slowDumped := false
	for {
		select {
		case <-ctx.Done():
			return "shutdown"
		case <-cs.d.sm.CloseChan():
			return cs.reasonString("smux closed")
		case <-ticker.C:
			if cs.unhealthy.Load() {
				return cs.reasonString("marked unhealthy")
			}
			if cs.d.sm.IsClosed() {
				return "smux closed"
			}
			active := cs.active.Load()
			if active == 0 {
				slowDumped = false
				continue
			}
			waitSnd := kcpWaitSnd(cs.d.ks)
			last := cs.lastProgress.Load()
			if last == 0 {
				continue
			}
			since := time.Since(time.Unix(0, last))
			if since > 12*time.Second && !slowDumped {
				// Dump a stack snapshot for a session carrying streams that
				// have made no application progress for a while. Only the
				// combined WaitSnd/active condition below tears the session
				// down; this dump also catches receive-side stalls where
				// WaitSnd stays 0 (e.g. KCP peer window exhausted).
				slowDumped = true
				c.logger.Printf("session[%d] no progress for %s with %d active streams and WaitSnd=%d (diagnostic dump)", cs.id, since.Round(time.Millisecond), active, waitSnd)
				c.dumpDiagnostics(fmt.Sprintf("session[%d] no progress for %s", cs.id, since.Round(time.Millisecond)))
			} else if since <= 12*time.Second {
				slowDumped = false
			}
			if waitSnd < sessionStallWaitSnd {
				continue
			}
			if since <= sessionStallTimeout {
				continue
			}
			reason := fmt.Sprintf("no progress for %s with %d active streams and WaitSnd=%d", since.Round(time.Millisecond), active, waitSnd)
			c.logger.Printf("session[%d] stall detected: %s", cs.id, reason)
			cs.markUnhealthy(reason)
			c.dumpDiagnostics("session stall: " + reason)
			return reason
		}
	}
}

// pickSession chooses the healthy session with the least backlog. Backlog is
// active stream count first, then KCP WaitSnd (unsent + unacknowledged
// segments). Ties go to the least recently assigned session so load spreads
// across the pool.
func (c *Client) pickSession() *clientSession {
	var best *clientSession
	var bestScore int64
	var bestSeq uint64
	for _, slot := range c.slots {
		cs := slot.get()
		if cs == nil || !cs.health() {
			continue
		}
		ws := kcpWaitSnd(cs.d.ks)
		if ws < 0 {
			ws = 0
		}
		score := int64(cs.active.Load())*1_000_000 + int64(ws)
		seq := cs.assigned.Load()
		if best == nil || score < bestScore || (score == bestScore && seq < bestSeq) {
			best, bestScore, bestSeq = cs, score, seq
		}
	}
	if best != nil {
		best.assigned.Store(c.assignSeq.Add(1))
	}
	return best
}

// openPoolStream picks the least backlogged healthy session and opens a smux
// stream on it. If OpenStream fails (session just died), it marks that
// session unhealthy and tries the next one.
func (c *Client) openPoolStream() (*clientSession, *smux.Stream, error) {
	var lastErr error
	for tries := 0; tries < len(c.slots)+1; tries++ {
		cs := c.pickSession()
		if cs == nil {
			if lastErr != nil {
				return nil, nil, lastErr
			}
			return nil, nil, errNoHealthySession
		}
		cs.active.Add(1)
		stream, err := cs.d.sm.OpenStream()
		if err != nil {
			cs.active.Add(-1)
			cs.markUnhealthy("open stream: " + err.Error())
			lastErr = err
			continue
		}
		cs.touch()
		return cs, stream, nil
	}
	if lastErr == nil {
		lastErr = errNoHealthySession
	}
	return nil, nil, lastErr
}

// progressStream wraps a smux.Stream and refreshes its session's progress
// timestamp whenever application bytes move.
type progressStream struct {
	*smux.Stream
	cs *clientSession
}

func (p *progressStream) Read(b []byte) (int, error) {
	n, err := p.Stream.Read(b)
	if n > 0 {
		p.cs.touch()
	}
	return n, err
}

func (p *progressStream) Write(b []byte) (int, error) {
	n, err := p.Stream.Write(b)
	if n > 0 {
		p.cs.touch()
	}
	return n, err
}

// WriteTo avoids inheriting smux.Stream.WriteTo, which would bypass
// progressStream.Read and therefore never refresh the session's progress
// timestamp during downloads.
func (p *progressStream) WriteTo(w io.Writer) (int64, error) {
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, rerr := p.Read(buf)
		if n > 0 {
			wn, werr := w.Write(buf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
			if wn != n {
				return total, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return total, nil
			}
			return total, rerr
		}
	}
}

// poolSessionSnapshot is a point-in-time view of one slot for stats/diag.
type poolSessionSnapshot struct {
	ID          int
	Up          bool
	Healthy     bool
	Active      int
	WaitSnd     int
	SRTT        int32 // ms
	RTO         uint32
	RxBytes     uint64
	TxBytes     uint64
	RxSegments  uint64
	TxSegments  uint64
	RxDropped   uint64
	RxReplay    uint64
	RxBadAuth   uint64
	LastProgAge time.Duration
	Reason      string
}

func (c *Client) poolSnapshots() []poolSessionSnapshot {
	out := make([]poolSessionSnapshot, 0, len(c.slots))
	now := time.Now()
	for _, slot := range c.slots {
		snap := poolSessionSnapshot{ID: slot.id}
		cs := slot.get()
		if cs == nil || cs.d == nil {
			out = append(out, snap)
			continue
		}
		snap.Up = true
		snap.Healthy = cs.health()
		snap.Active = int(cs.active.Load())
		snap.WaitSnd = kcpWaitSnd(cs.d.ks)
		if cs.d.ks != nil {
			snap.SRTT = cs.d.ks.GetSRTT()
			snap.RTO = cs.d.ks.GetRTO()
		}
		if cs.d.pc != nil {
			st := cs.d.pc.Stats()
			snap.RxBytes = st.RxBytes
			snap.TxBytes = st.TxBytes
			snap.RxSegments = st.RxSegments
			snap.TxSegments = st.TxSegments
			snap.RxDropped = st.RxDropped
			snap.RxReplay = st.RxReplay
			snap.RxBadAuth = st.RxBadAuth
		}
		if last := cs.lastProgress.Load(); last > 0 {
			snap.LastProgAge = now.Sub(time.Unix(0, last))
		}
		snap.Reason = cs.reasonString("")
		out = append(out, snap)
	}
	return out
}

// healthySessionCount reports how many pool sessions can accept new streams.
func (c *Client) healthySessionCount() int {
	n := 0
	for _, slot := range c.slots {
		if cs := slot.get(); cs != nil && cs.health() {
			n++
		}
	}
	return n
}

// totalRawRxBytes sums received FakeTCP payload bytes over all pool sessions.
func (c *Client) totalRawRxBytes() uint64 {
	rx, _, _ := c.rawTotals()
	return rx
}

// rawTotals returns aggregate FakeTCP rx/tx payload bytes and rx_dropped over
// all pool sessions (used by tests and diagnostics).
func (c *Client) rawTotals() (rx, tx, dropped uint64) {
	for _, snap := range c.poolSnapshots() {
		rx += snap.RxBytes
		tx += snap.TxBytes
		dropped += snap.RxDropped
	}
	return rx, tx, dropped
}

// kcpWaitSnd returns the KCP WaitSnd (snd_buf.Len()+snd_queue.Len()) of a
// UDPSession. kcp-go v5.6.70 keeps the *KCP in an unexported field and does
// not expose WaitSnd on UDPSession, so we read the field by its reflected
// offset. If the kcp-go layout ever changes the helper returns -1 and callers
// fall back to active-stream count only.
func kcpWaitSnd(ks *kcp.UDPSession) (n int) {
	if ks == nil {
		return 0
	}
	n = -1
	defer func() {
		if recover() != nil {
			n = -1
		}
	}()
	t := reflect.TypeOf(ks).Elem()
	f, ok := t.FieldByName("kcp")
	if !ok || f.Type != reflect.TypeOf((*kcp.KCP)(nil)) {
		return -1
	}
	kp := *(**kcp.KCP)(unsafe.Add(unsafe.Pointer(ks), f.Offset))
	if kp == nil {
		return 0
	}
	return kp.WaitSnd()
}

// kcpWindowStats reads the send/receive window counters from a UDPSession's
// unexported *kcp.KCP. It returns zeros if the layout does not match.
func kcpWindowStats(ks *kcp.UDPSession) (st kcp.KCPWindowStats) {
	if ks == nil {
		return st
	}
	defer func() {
		if recover() != nil {
			st = kcp.KCPWindowStats{}
		}
	}()
	t := reflect.TypeOf(ks).Elem()
	f, ok := t.FieldByName("kcp")
	if !ok || f.Type != reflect.TypeOf((*kcp.KCP)(nil)) {
		return st
	}
	kp := *(**kcp.KCP)(unsafe.Add(unsafe.Pointer(ks), f.Offset))
	if kp == nil {
		return st
	}
	return kp.WindowStats()
}

// diagnosticsPath is where timeout/stall diagnostics (including full goroutine
// stacks) are appended. XU_DIAG_FILE overrides the default temp-dir file.
func diagnosticsPath() string {
	if p := strings.TrimSpace(os.Getenv("XU_DIAG_FILE")); p != "" {
		return p
	}
	return filepath.Join(os.TempDir(), "xu-one-diag.log")
}

// dumpDiagnostics appends a diagnostic snapshot for every pool session plus a
// full goroutine stack to diagnosticsPath, and logs the session summary. The
// dump is throttled so a burst of simultaneous timeouts writes one record.
func (c *Client) dumpDiagnostics(reason string) {
	now := time.Now()
	last := c.lastDiag.Load()
	if last != 0 && now.UnixNano()-last < int64(3*time.Second) {
		return
	}
	if !c.lastDiag.CompareAndSwap(last, now.UnixNano()) {
		return
	}

	ksn := readKCPSnmp()
	var b strings.Builder
	fmt.Fprintf(&b, "\n===== xu-one diagnostics %s =====\n", now.Format(time.RFC3339))
	fmt.Fprintf(&b, "reason: %s\n", reason)
	fmt.Fprintf(&b, "kcp_global: retrans=%d lost=%d fec_recovered=%d fec_errs=%d bad_crypto=%d in_seg=%d out_seg=%d\n",
		ksn.RetransSegs, ksn.LostSegs, ksn.FECRecovered, ksn.FECErrs, ksn.BadCrypto, ksn.InSegs, ksn.OutSegs)
	fmt.Fprintf(&b, "note: kcp-go v5.6.70 exposes Retrans/Lost only process-wide (kcp.DefaultSnmp); per-session WaitSnd and SRTT below are exact for each session.\n")

	snaps := c.poolSnapshots()
	var summary []string
	for _, s := range snaps {
		if !s.Up {
			line := fmt.Sprintf("session[%d]: down", s.ID)
			b.WriteString(line + "\n")
			summary = append(summary, line)
			continue
		}
		line := fmt.Sprintf("session[%d]: healthy=%t active_streams=%d waitsnd=%d srtt_ms=%d rto_ms=%d rx_bytes=%d tx_bytes=%d rx_dropped=%d rx_replay=%d rx_bad_auth=%d last_progress_age_ms=%d retrans_global=%d lost_global=%d reason=%q",
			s.ID, s.Healthy, s.Active, s.WaitSnd, s.SRTT, s.RTO, s.RxBytes, s.TxBytes,
			s.RxDropped, s.RxReplay, s.RxBadAuth, s.LastProgAge.Milliseconds(),
			ksn.RetransSegs, ksn.LostSegs, s.Reason)
		b.WriteString(line + "\n")
		summary = append(summary, line)
	}
	goro, heap := runtimeStats()
	fmt.Fprintf(&b, "runtime: goroutines=%d heap_mb=%.1f\n", goro, heap)
	b.WriteString("--- goroutine stacks ---\n")
	stack := make([]byte, 1<<20)
	n := runtime.Stack(stack, true)
	if n >= len(stack) {
		b.WriteString("(goroutine stack dump truncated at 1 MiB)\n")
	}
	b.Write(stack[:n])
	if len(stack) > 0 && (n == 0 || stack[n-1] != '\n') {
		b.WriteByte('\n')
	}
	b.WriteString("===== end diagnostics =====\n")

	path := diagnosticsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			_, werr := f.WriteString(b.String())
			cerr := f.Close()
			if werr != nil || cerr != nil {
				c.logger.Printf("diagnostics: write %s failed: %v %v", path, werr, cerr)
			}
		} else {
			c.logger.Printf("diagnostics: open %s failed: %v", path, err)
		}
	}
	for _, line := range summary {
		c.logger.Printf("diagnostics %s", line)
	}
	c.logger.Printf("diagnostics written to %s (reason: %s)", path, reason)
}

// closeAll closes every pool session; used when a client stops.
func (c *Client) closeAll() {
	for _, slot := range c.slots {
		if cs := slot.get(); cs != nil {
			cs.markUnhealthy("client closing")
			cs.close()
		}
	}
}

// Ensure interfaces compile as expected.
var (
	_ io.ReadWriteCloser = (*progressStream)(nil)
	_                    = errNoHealthySession
)
