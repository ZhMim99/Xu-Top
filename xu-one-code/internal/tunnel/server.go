package tunnel

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

// configureKCP applies the Xu-One KCP parameters. Both client and server must
// run in stream mode with matching MTU, window and FEC settings.
func configureKCP(sess *kcp.UDPSession, mtu, sendWindow, recvWindow int) {
	if sendWindow <= 0 {
		sendWindow = DefaultKCPWindow
	}
	if recvWindow <= 0 {
		recvWindow = DefaultKCPWindow
	}
	sess.SetStreamMode(true)
	// Keep the 20ms flush interval: a v0.4 experiment with 10ms on the
	// AWS 100mbit/50ms netem profile increased KCP retransmissions ~10x and
	// lowered throughput, so 20ms is retained.
	sess.SetNoDelay(1, 20, 2, 1)
	sess.SetWindowSize(sendWindow, recvWindow)
	sess.SetACKNoDelay(false)
	if !sess.SetMtu(mtu) {
		sess.SetMtu(DefaultMTU)
	}
}

// newSmuxConfig returns the smux settings used on both ends. Protocol version
// 2 has per-stream receive windows, which keeps one large download from
// starving interactive streams. Keep-alives detect a dead tunnel within ~30s.
//
// Large stream/session buffers keep high-BDP links full (16 MiB session,
// 8 MiB per stream). Head-of-line blocking of a closed bulk stream is instead
// bounded by the KCP send window (see kcp_send_window): smux/TLS writes block
// once KCP has that many unacknowledged segments, so at most one send window
// of old bytes can sit ahead of a new stream's SYN in the KCP byte stream.
func newSmuxConfig() *smux.Config {
	c := smux.DefaultConfig()
	c.Version = 2
	c.KeepAliveInterval = 10 * time.Second
	c.KeepAliveTimeout = 30 * time.Second
	c.MaxFrameSize = 32768
	c.MaxReceiveBuffer = 16 << 20
	// Per-stream receive window: 2 MiB was marginal for high-BDP 4K streams
	// (a 250 Mbps stream at 80 ms RTT holds ~2.5 MiB in flight), so raise it
	// to 8 MiB while keeping the 16 MiB session-wide cap.
	c.MaxStreamBuffer = 8 << 20
	return c
}

// Server accepts FakeTCP/KCP sessions, authenticates them with pinned mutual
// TLS 1.3 and proxies each smux stream to the requested TCP target.
type Server struct {
	cfg      ServerConfig
	tlsConf  *tls.Config
	logger   *log.Logger
	slots    *sessionSlots
	block    kcp.BlockCrypt
	synAuth  *synAuth
	verifyIn func([]byte) bool // authenticates inbound (client->server) KCP payloads
	limiters *clientRateLimiters
	budget   *InflightBudgetManager
	pc       *faketcp.PacketConn // set in Run before any session goroutine starts

	// diagSessions tracks active sessions for the 5-second diagnostic snapshot
	// (per-session WaitSnd, retransmissions and SRTT).
	diagMu       sync.Mutex
	diagSessions map[*kcp.UDPSession]string

	// AllowLocalTargets allows dialing loopback/private/link-local targets.
	// It exists only for tests; never enable it on a real server.
	AllowLocalTargets bool
}

// NewServer loads the certificate and key from disk and prepares the server.
func NewServer(cfg ServerConfig, logger *log.Logger) (*Server, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	certPEM, err := os.ReadFile(cfg.CertFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cfg.CertFile, err)
	}
	keyPEM, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cfg.KeyFile, err)
	}
	tlsConf, err := ServerTLSConfig(certPEM, keyPEM, cfg.ClientPin)
	if err != nil {
		return nil, err
	}
	block, err := newKCPBlock(cfg.PSK, false)
	if err != nil {
		return nil, err
	}
	synAuth, err := newSynAuth(cfg.PSK)
	if err != nil {
		return nil, err
	}
	verifyIn, err := newPayloadVerifier(cfg.PSK, true)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	return &Server{
		cfg:          cfg,
		tlsConf:      tlsConf,
		logger:       logger,
		slots:        newSessionSlots(cfg.MaxSessions),
		block:        block,
		synAuth:      synAuth,
		verifyIn:     verifyIn,
		limiters:     newClientRateLimitersWithCatchup(txBytesPerSec(cfg.TxRateKBps), time.Duration(cfg.PostLimiterCatchupMs)*time.Millisecond),
		budget:       newInflightBudgetManager(cfg),
		diagSessions: make(map[*kcp.UDPSession]string),
	}, nil
}

// Run listens on the FakeTCP port and serves until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	ip := net.ParseIP(s.cfg.Listen)
	if ip == nil {
		auto, err := AutodetectListenIP()
		if err != nil {
			return fmt.Errorf("config listen is empty and no global unicast address was found: %w", err)
		}
		ip = auto
	}
	opts := faketcp.Options{
		SynAuth:          s.synAuth,
		VerifyPayload:    s.verifyIn,
		ReplayProtection: true,
	}
	// One shared token bucket per client key (IP or IPv6 /64), limiting the
	// aggregate FakeTCP wire rate of all sessions for that client.
	if s.limiters != nil {
		opts.SendLimiterFor = s.limiters.forAddr
	}
	pc, err := faketcp.ListenWithOptions(ip, s.cfg.Port, opts)
	if err != nil {
		return err
	}
	defer pc.Close()
	s.pc = pc
	s.startDiagHTTP(ctx)
	if s.budget != nil {
		go s.budget.run(ctx)
	}

	ln, err := kcp.ServeConn(s.block, s.cfg.FECData, s.cfg.FECParity, pc)
	if err != nil {
		return fmt.Errorf("kcp serve: %w", err)
	}
	defer ln.Close()

	s.logger.Printf("listening on %s (FakeTCP+SYN-HMAC, KCP stream mode XChaCha20-Poly1305 fec=%d/%d kcp_send=%d kcp_recv=%d mtu=%d, TLS 1.3 mutual pinning, smux v2, tx_rate=%dkbps, auth_timeout=%s)",
		pc.LocalAddr(), s.cfg.FECData, s.cfg.FECParity, s.cfg.KCPSendWindow, s.cfg.KCPRecvWindow, s.cfg.MTU, s.cfg.TxRateKBps, authTimeout)
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
			_ = pc.Close()
		case <-stop:
		}
	}()
	defer close(stop)

	go s.statsLoop(ctx, pc)

	for {
		sess, err := ln.AcceptKCP()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("kcp accept: %w", err)
		}
		// Take a session slot, evicting the oldest unauthenticated session when
		// the limit is reached; only fully authenticated sessions cause a
		// rejection.
		if !s.slots.acquire(sess) {
			s.logger.Printf("session limit reached (%d authenticated sessions), rejecting %s", s.cfg.MaxSessions, sess.RemoteAddr())
			_ = sess.Close()
			continue
		}
		go s.handleSession(sess)
	}
}

func (s *Server) statsLoop(ctx context.Context, pc *faketcp.PacketConn) {
	t := time.NewTicker(statsInterval)
	defer t.Stop()
	cpu := newCPUSampler()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st := pc.Stats()
			ks := readKCPSnmp()
			goro, heap := runtimeStats()
			s.logger.Printf("stats peers=%d rx_seg=%d tx_seg=%d rx_bytes=%d tx_bytes=%d rx_dropped=%d rx_replay=%d rx_bad_auth=%d rst=%d tx_err=%d syn_ok=%d syn_evicted=%d syn_rejected=%d syn_auth_fail=%d sessions=%d/%d | kcp retrans=%d lost=%d fec_recovered=%d fec_errs=%d bad_crypto=%d in_seg=%d out_seg=%d | goroutines=%d heap_mb=%.1f",
				st.Peers, st.RxSegments, st.TxSegments, st.RxBytes, st.TxBytes, st.RxDropped, st.RxReplay, st.RxBadAuth, st.RxRST, st.TxErrors,
				st.SynOK, st.SynEvicted, st.SynRejected, st.SynAuthFail, s.slots.inUse(), s.cfg.MaxSessions,
				ks.RetransSegs, ks.LostSegs, ks.FECRecovered, ks.FECErrs, ks.BadCrypto, ks.InSegs, ks.OutSegs, goro, heap)
			s.logLimiterDiag()
			s.logBudgetDiag()
			s.logSessionDiag()
			if cores := cpu.sample(); len(cores) > 0 {
				var b []byte
				for i, pct := range cores {
					if i > 0 {
						b = append(b, ',')
					}
					b = append(b, []byte(fmt.Sprintf("%d:%.1f", i, pct))...)
				}
				s.logger.Printf("diag cpu cores=%s", string(b))
			}
		}
	}
}

// trackDiagSession/untrackDiagSession maintain the active session map used by
// the periodic diagnostic log.
func (s *Server) trackDiagSession(kc *kcp.UDPSession, remote string) {
	s.diagMu.Lock()
	if s.diagSessions == nil {
		s.diagSessions = make(map[*kcp.UDPSession]string)
	}
	s.diagSessions[kc] = remote
	s.diagMu.Unlock()
}

func (s *Server) untrackDiagSession(kc *kcp.UDPSession) {
	s.diagMu.Lock()
	delete(s.diagSessions, kc)
	s.diagMu.Unlock()
}

func (s *Server) logLimiterDiag() {
	for _, e := range s.limiters.snapshot() {
		s.logger.Printf("diag limiter key=%s limiter_rate=%.0fB/s limiter_burst=%.0fB limiter_allowed=%d limiter_wait_ms=%.1f limiter_calls=%d limiter_throttled=%d | shape_rate=%.0fB/s shape_burst=%.0fB shape_allowed=%d shape_wait_ms=%.1f shape_calls=%d shape_throttled=%d",
			e.Key, e.Limiter.RateBytesPerSec, e.Limiter.BurstBytes, e.Limiter.AllowedBytes,
			float64(e.Limiter.WaitNanos)/1e6, e.Limiter.WaitCalls, e.Limiter.ThrottledCalls,
			e.Shape.RateBytesPerSec, e.Shape.BurstBytes, e.Shape.AllowedBytes,
			float64(e.Shape.WaitNanos)/1e6, e.Shape.WaitCalls, e.Shape.ThrottledCalls)
	}
}

func (s *Server) logBudgetDiag() {
	bs := s.budget.snapshot()
	if bs == nil {
		return
	}
	for _, c := range bs.Clients {
		s.logger.Printf("diag budget key=%s rtt0_ms=%.1f desired=%d budget=%d active=%d idle=%d idle_deduct=%d waitsnd=%d global_used=%d/%d",
			c.Key, c.RTT0ms, c.Desired, c.Budget, c.Active, c.Idle, c.IdleDeduct, c.WaitSnd, bs.GlobalUsed, bs.GlobalBudget)
	}
}

func (s *Server) logSessionDiag() {
	s.diagMu.Lock()
	type entry struct {
		kc     *kcp.UDPSession
		remote string
	}
	entries := make([]entry, 0, len(s.diagSessions))
	for kc, remote := range s.diagSessions {
		entries = append(entries, entry{kc: kc, remote: remote})
	}
	s.diagMu.Unlock()
	for _, e := range entries {
		ws := kcpWindowStats(e.kc)
		sent, retrans, lost := e.kc.LossCounters()
		s.logger.Printf("diag session=%s waitsnd=%d retrans=%d sent=%d lost=%d srtt_ms=%.1f rto=%d snd_wnd=%d rmt_wnd=%d snd_q=%d snd_buf=%d",
			e.remote, kcpWaitSnd(e.kc), retrans, sent, lost,
			float64(e.kc.GetSRTT()), e.kc.GetRTO(), ws.SndWnd, ws.RmtWnd, ws.SndQueue, ws.SndBuf)
	}
}

func (s *Server) handleSession(kc *kcp.UDPSession) {
	// Register this session with its client's shared rate-limit bucket for
	// the lifetime of the session.
	limiterKey := s.limiters.acquire(kc.RemoteAddr())
	shapeLimiter := s.limiters.shape(limiterKey)
	defer s.limiters.release(limiterKey)

	configureKCP(kc, s.cfg.MTU, s.cfg.KCPSendWindow, s.cfg.KCPRecvWindow)
	if s.budget != nil {
		s.budget.register(limiterKey, kc, kc.RemoteAddr().String(), s.cfg.KCPRecvWindow)
		defer s.budget.unregister(kc)
	}
	s.trackDiagSession(kc, kc.RemoteAddr().String())
	defer s.untrackDiagSession(kc)
	defer s.slots.release(kc)
	defer kc.Close()
	remote := kc.RemoteAddr().String()
	if os.Getenv("XU_DIAG_WAITSND") != "" {
		diagDone := make(chan struct{})
		defer close(diagDone)
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-diagDone:
					return
				case <-t.C:
					ws := kcpWindowStats(kc)
					s.logger.Printf("diag session %s waitsnd=%d srtt=%d rto=%d snd_wnd=%d rmt_wnd=%d rcv_wnd=%d mss=%d mtu=%d cwnd=%d ssthresh=%d nocwnd=%d snd_q=%d snd_buf=%d snd_una=%d snd_nxt=%d",
						remote, kcpWaitSnd(kc), kc.GetSRTT(), kc.GetRTO(),
						ws.SndWnd, ws.RmtWnd, ws.RcvWnd, ws.MSS, ws.MTU, ws.Cwnd, ws.Ssthresh, ws.NoCwnd,
						ws.SndQueue, ws.SndBuf, ws.SndUna, ws.SndNxt)
				}
			}
		}()
	}

	// Outgoing FakeTCP segments are paced per client inside the shared
	// token bucket; TLS writes are split into <= MSS chunks so each session's
	// local KCP pending queue stays bounded by kcp_send_window.
	transport := newBoundedWriteConnPaced(kc, s.cfg.MTU, shapeLimiter, kc.FECWireFactor)
	tlsConn := tls.Server(transport, s.tlsConf)
	_ = tlsConn.SetDeadline(time.Now().Add(authTimeout))
	if err := tlsConn.Handshake(); err != nil {
		s.logger.Printf("session %s: TLS handshake failed: %v", remote, err)
		return
	}
	_ = tlsConn.SetDeadline(time.Time{})
	s.slots.markAuthenticated(kc)
	var stopFEC func()
	if s.pc != nil {
		remoteAddr := kc.RemoteAddr()
		stopFEC = startFECController(kc, s.cfg.FECParity, autoFECEnabled(s.cfg.AutoFEC), s.logger, func() (uint64, uint64) {
			g, d, ok := s.pc.PeerWireStats(remoteAddr)
			if !ok {
				return 0, 0
			}
			return g, d
		})
		defer stopFEC()
	}
	sessionState := newServerSessionState()

	sm, err := smux.Server(tlsConn, newSmuxConfig())
	if err != nil {
		s.logger.Printf("session %s: smux: %v", remote, err)
		return
	}
	defer sm.Close()
	s.logger.Printf("session %s: up", remote)
	defer s.logger.Printf("session %s: closed", remote)

	for {
		stream, err := sm.AcceptStream()
		if err != nil {
			return
		}
		go s.handleStream(sm, stream, remote, sessionState)
	}
}

func (s *Server) handleStream(sess *smux.Session, stream *smux.Stream, session string, sessionState *serverSessionState) {
	defer stream.Close()

	_ = stream.SetReadDeadline(time.Now().Add(15 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(stream, first[:]); err != nil {
		s.logger.Printf("session %s: bad request: %v", session, err)
		return
	}
	if first[0] == 0 {
		// Control stream: [atyp=0] followed by 4-byte big-endian stream IDs to
		// cancel. It carries no target traffic and is not counted as an active
		// budget stream.
		_ = stream.SetReadDeadline(time.Time{})
		s.handleControlStream(stream, sessionState)
		return
	}
	atyp := first[0]
	addr, port, err := readRequestAfterATYP(stream, atyp)
	if err != nil {
		s.logger.Printf("session %s: bad request: %v", session, err)
		return
	}
	_ = stream.SetReadDeadline(time.Time{})

	target := HostPort(atyp, addr, port)
	conn, err := dialTarget(target, s.AllowLocalTargets)
	if err != nil {
		s.logger.Printf("session %s: dial %s: %v", session, target, err)
		_, _ = stream.Write([]byte{ReplyFailure})
		return
	}
	streamID := stream.ID()
	cancelFn := func() {
		_ = conn.Close()
		_ = stream.Close()
	}
	sessionState.addCancel(streamID, cancelFn)
	defer sessionState.removeCancel(streamID)
	if n, err := stream.Write([]byte{ReplyOK}); err != nil {
		_ = conn.Close()
		if n > 0 || !isBenignClosedStreamError(err) {
			_ = sess.Close()
		}
		return
	}
	if RelayHalfCloseIdle(stream, conn, serverHalfCloseIdle) {
		// A failed/short write into the smux stream can leave a partial frame;
		// close the whole session so the peer's recvLoop cannot stall waiting
		// for bytes that will never arrive.
		_ = sess.Close()
	}
	_ = conn.Close()
}

// handleControlStream reads cancel requests (4-byte stream IDs) sent by the
// client over a session's control stream and closes the corresponding target
// connection immediately. This prevents a cancelled bulk download from
// continuing to feed stale bytes into the smux/KCP queue ahead of new streams.
func (s *Server) handleControlStream(stream *smux.Stream, sessionState *serverSessionState) {
	defer stream.Close()
	var buf [4]byte
	for {
		if _, err := io.ReadFull(stream, buf[:]); err != nil {
			return
		}
		sessionState.cancel(binary.BigEndian.Uint32(buf[:]))
	}
}

// serverHalfCloseIdle is how long a server-side target connection may sit
// without moving data after the client half-closed the stream (e.g. browser
// cancelled a range request) before it is closed.
const serverHalfCloseIdle = 10 * time.Second

var errBlockedTarget = errors.New("target address is not allowed (private, loopback or link-local)")

// dialTarget dials target ("host:port") after checking every resolved
// address, so the proxy cannot be used to reach the server's own private or
// loopback services.
func dialTarget(target string, allowLocal bool) (net.Conn, error) {
	d := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !allowLocal {
		d.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			if isBlockedIP(ip) {
				return errBlockedTarget
			}
			return nil
		}
	}
	return d.Dial("tcp", target)
}

func isBlockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return true
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsPrivate() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		switch {
		case b[0] == 0: // 0.0.0.0/8
			return true
		case b[0] == 100 && b[1] >= 64 && b[1] <= 127: // 100.64.0.0/10 CGNAT
			return true
		case b[0] == 169 && b[1] == 254: // link-local
			return true
		case b[0] == 192 && b[1] == 0 && b[2] == 0: // 192.0.0.0/24 IETF protocol assignments
			return true
		case b[0] >= 240: // 240.0.0.0/4 reserved / broadcast
			return true
		}
	}
	return false
}

// AutodetectListenIP returns the first global unicast address of an up
// interface, preferring IPv6.
func AutodetectListenIP() (net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var v4 net.IP
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			if ip.To4() == nil {
				if ip.IsGlobalUnicast() && !ip.IsPrivate() {
					return ip, nil
				}
				continue
			}
			if ip.IsGlobalUnicast() && !ip.IsPrivate() && v4 == nil {
				v4 = ip
			}
		}
	}
	if v4 != nil {
		return v4, nil
	}
	return nil, errors.New("no global unicast address on any interface")
}
