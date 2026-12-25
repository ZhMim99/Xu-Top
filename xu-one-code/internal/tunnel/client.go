package tunnel

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

// Client exposes a local SOCKS5 proxy and forwards every connection through a
// pool of independent FakeTCP/KCP tunnels to the server.
type Client struct {
	cfg          ClientConfig
	tlsConf      *tls.Config
	logger       *log.Logger
	block        kcp.BlockCrypt
	synAuth      *synAuth
	verifyIn     func([]byte) bool    // authenticates inbound (server->client) KCP payloads
	limiter      *faketcp.RateLimiter // shared by every session in this client's pool
	shapeLimiter *faketcp.RateLimiter // pre-KCP smoothing bucket (below limiter)

	slots     []*sessionSlot
	assignSeq atomic.Uint64
	lastDiag  atomic.Int64
}

// NewClient validates the config and builds the pinned TLS client config.
func NewClient(cfg ClientConfig, logger *log.Logger) (*Client, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	tlsConf, err := ClientTLSConfig([]byte(cfg.ClientCert), []byte(cfg.ClientKey), cfg.CertPin)
	if err != nil {
		return nil, err
	}
	block, err := newKCPBlock(cfg.PSK, true)
	if err != nil {
		return nil, err
	}
	synAuth, err := newSynAuth(cfg.PSK)
	if err != nil {
		return nil, err
	}
	verifyIn, err := newPayloadVerifier(cfg.PSK, false)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	slots := make([]*sessionSlot, cfg.SessionPool)
	for i := range slots {
		slots[i] = &sessionSlot{id: i}
	}
	limits := txBytesPerSec(cfg.TxRateKBps)
	return &Client{
		cfg:          cfg,
		tlsConf:      tlsConf,
		logger:       logger,
		block:        block,
		synAuth:      synAuth,
		verifyIn:     verifyIn,
		limiter:      faketcp.NewRateLimiter(limits),
		shapeLimiter: faketcp.NewRateLimiter(int64(float64(limits) * prePacerRatio)),
		slots:        slots,
	}, nil
}

// Run starts the SOCKS5 listener and keeps the tunnel pool connected until
// ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", c.cfg.SocksListen)
	if err != nil {
		return fmt.Errorf("listen SOCKS5 on %s: %w", c.cfg.SocksListen, err)
	}
	defer ln.Close()
	c.logger.Printf("SOCKS5 proxy listening on %s -> tunnel to %s (pool=%d FakeTCP+SYN-HMAC, KCP XChaCha20-Poly1305 fec=%d/%d kcp_send=%d kcp_recv=%d mtu=%d tx_rate=%dkbps)",
		ln.Addr(), c.cfg.Server, c.cfg.SessionPool, c.cfg.FECData, c.cfg.FECParity, c.cfg.KCPSendWindow, c.cfg.KCPRecvWindow, c.cfg.MTU, c.cfg.TxRateKBps)

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		go c.closeAll()
	}()
	startClientDiagHTTP(ctx, c)
	go c.statsLoop(ctx)
	go c.maintainPool(ctx)

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept: %w", err)
		}
		go c.serveSocks(conn)
	}
}

// Check opens one tunnel session (FakeTCP handshake, KCP, TLS 1.3 mutual
// pinning) and closes it again. It is used by `xuone-client -check`.
func (c *Client) Check(ctx context.Context) error {
	start := time.Now()
	d, err := c.dialOnce(ctx)
	if err != nil {
		return err
	}
	d.cleanup()
	c.logger.Printf("tunnel check ok in %s (FakeTCP handshake + TLS 1.3 mutual pinning + smux)", time.Since(start).Round(time.Millisecond))
	return nil
}

// statsLoop prints KCP retransmission / loss / FEC-recovery counters, the
// aggregate FakeTCP receive-drop counter and a per-session pool summary every
// statsInterval (5s). KCP retrans/lost/FEC counters are process-wide
// (kcp-go keeps them in kcp.DefaultSnmp); WaitSnd and SRTT are per session.
func (c *Client) statsLoop(ctx context.Context) {
	t := time.NewTicker(statsInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ksn := readKCPSnmp()
			snaps := c.poolSnapshots()
			var rxDropped, rxReplay, rxBadAuth uint64
			var srtt int32
			var rto uint32
			up, healthy := 0, 0
			var per strings.Builder
			for i, s := range snaps {
				if s.Up {
					up++
				}
				if s.Healthy {
					healthy++
				}
				rxDropped += s.RxDropped
				rxReplay += s.RxReplay
				rxBadAuth += s.RxBadAuth
				if s.SRTT > srtt {
					srtt = s.SRTT
				}
				if s.RTO > rto {
					rto = s.RTO
				}
				if i > 0 {
					per.WriteByte(' ')
				}
				fmt.Fprintf(&per, "%d:%s a=%d ws=%d srtt=%d", s.ID, upState(s), s.Active, s.WaitSnd, s.SRTT)
			}
			goro, heap := runtimeStats()
			c.logger.Printf("kcp stats retrans=%d lost=%d fec_recovered=%d fec_errs=%d bad_crypto=%d rx_dropped=%d rx_replay=%d rx_bad_auth=%d in_seg=%d out_seg=%d srtt_ms=%d rto_ms=%d connected=%t pool_up=%d/%d pool_healthy=%d goroutines=%d heap_mb=%.1f pool=[%s]",
				ksn.RetransSegs, ksn.LostSegs, ksn.FECRecovered, ksn.FECErrs, ksn.BadCrypto, rxDropped, rxReplay, rxBadAuth, ksn.InSegs, ksn.OutSegs, srtt, rto, healthy > 0, up, len(snaps), healthy, goro, heap, per.String())
		}
	}
}

func upState(s poolSessionSnapshot) string {
	switch {
	case !s.Up:
		return "down"
	case !s.Healthy:
		return "bad"
	default:
		return "up"
	}
}

// clientIdleTimeout is how long the client tolerates receiving no bytes at all
// from the server before treating a tunnel session as dead and reconnecting.
// smux on both ends sends a keepalive NOP every 10s, so a healthy link (even
// idle or lossy) always delivers inbound bytes well within this window.
const clientIdleTimeout = 35 * time.Second

// livenessConn refreshes a read deadline before every Read once active is set
// (i.e. after the TLS handshake, where the fixed handshake deadline applies).
// If a Read hits that deadline, smux v1.5.63 only stops its recvLoop without
// closing the Session, so onDead is invoked to close the session explicitly
// and let the slot rebuild it.
type livenessConn struct {
	net.Conn
	timeout time.Duration
	active  atomic.Bool
	onDead  atomic.Pointer[func()]

	fired atomic.Bool
}

func (c *livenessConn) Read(p []byte) (int, error) {
	if c.active.Load() {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	}
	n, err := c.Conn.Read(p)
	if err != nil && c.active.Load() {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && c.fired.CompareAndSwap(false, true) {
			if f := c.onDead.Load(); f != nil {
				(*f)()
			}
		}
	}
	return n, err
}

// dialOnce performs FakeTCP handshake -> KCP session -> TLS 1.3 handshake ->
// smux client session. The returned cleanup closes all layers.
func (c *Client) dialOnce(ctx context.Context) (*dialedSession, error) {
	raddr, err := net.ResolveUDPAddr("udp", c.cfg.Server)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", c.cfg.Server, err)
	}
	pc, err := faketcp.DialWithOptions(raddr, faketcp.Options{
		SynAuth:       c.synAuth,
		VerifyPayload: c.verifyIn,
		SendLimiter:   c.limiter,
	})
	if err != nil {
		return nil, err
	}
	ks, err := kcp.NewConn2(raddr, c.block, c.cfg.FECData, c.cfg.FECParity, pc)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("kcp session: %w", err)
	}
	configureKCP(ks, c.cfg.MTU, c.cfg.KCPSendWindow, c.cfg.KCPRecvWindow)

	// Every outgoing segment (data, FEC parity, retransmissions) is charged
	// to the client-wide shared token bucket inside FakeTCP's asynchronous
	// pacing queue; TLS writes are split into <= MSS chunks so each session's
	// local KCP queue stays bounded by kcp_send_window.
	transport := newBoundedWriteConnPaced(ks, c.cfg.MTU, c.shapeLimiter, ks.FECWireFactor)
	lc := &livenessConn{Conn: transport, timeout: clientIdleTimeout}
	tlsConn := tls.Client(lc, c.tlsConf)
	_ = tlsConn.SetDeadline(time.Now().Add(authTimeout))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = ks.Close()
		_ = pc.Close()
		return nil, fmt.Errorf("TLS handshake: %w", err)
	}
	_ = tlsConn.SetDeadline(time.Time{})
	lc.active.Store(true)

	sm, err := smux.Client(tlsConn, newSmuxConfig())
	if err != nil {
		_ = tlsConn.Close()
		_ = ks.Close()
		_ = pc.Close()
		return nil, fmt.Errorf("smux client: %w", err)
	}
	stopFEC := startFECController(ks, c.cfg.FECParity, autoFECEnabled(c.cfg.AutoFEC), c.logger, func() (uint64, uint64) {
		g, d, ok := pc.PeerWireStats(raddr)
		if !ok {
			return 0, 0
		}
		return g, d
	})
	closeSm := func() { _ = sm.Close() }
	lc.onDead.Store(&closeSm)
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			stopFEC()
			_ = sm.Close()
			_ = tlsConn.Close()
			_ = ks.Close()
			_ = pc.Close()
		})
	}
	return &dialedSession{sm: sm, ks: ks, pc: pc, cleanup: cleanup}, nil
}

// bufferedConn lets Relay read bytes that were already buffered by bufio.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return b.Conn.Close()
}

// serveSocks handles one local SOCKS5 connection (RFC 1928, CONNECT only).
func (c *Client) serveSocks(local net.Conn) {
	defer local.Close()
	_ = local.SetDeadline(time.Now().Add(20 * time.Second))

	br := bufio.NewReader(local)
	var greeting [2]byte
	if _, err := io.ReadFull(br, greeting[:]); err != nil || greeting[0] != 5 {
		return
	}
	methods := make([]byte, int(greeting[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// No authentication on the loopback listener: accept any method and pick
	// "no authentication required".
	if _, err := local.Write([]byte{5, 0}); err != nil {
		return
	}

	var head [4]byte
	if _, err := io.ReadFull(br, head[:]); err != nil || head[0] != 5 {
		return
	}
	cmd, atyp := head[1], head[3]
	var addr []byte
	switch atyp {
	case AtypIPv4:
		addr = make([]byte, 4)
		if _, err := io.ReadFull(br, addr); err != nil {
			return
		}
	case AtypIPv6:
		addr = make([]byte, 16)
		if _, err := io.ReadFull(br, addr); err != nil {
			return
		}
	case AtypDomain:
		lb, err := br.ReadByte()
		if err != nil || lb == 0 {
			return
		}
		addr = make([]byte, int(lb))
		if _, err := io.ReadFull(br, addr); err != nil {
			return
		}
	default:
		writeSocksReply(local, 0x08) // address type not supported
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return
	}
	port := uint16(pb[0])<<8 | uint16(pb[1])

	if cmd != 0x01 { // only CONNECT is supported
		writeSocksReply(local, 0x07)
		return
	}

	var (
		cs      *clientSession
		ps      *progressStream
		rep     [1]byte
		lastErr error
		lastStg string
	)
	cleanupAttempt := func() {
		if ps == nil {
			return
		}
		id := ps.ID()
		_ = ps.SetDeadline(time.Time{})
		_ = ps.Close()
		cs.active.Add(-1)
		cs.cancelStream(id)
		ps = nil
	}
	defer func() {
		if ps != nil {
			cleanupAttempt()
		}
	}()

	// A session can be a zombie for up to its liveness timeout after a server
	// restart. Retry stream setup on another session instead of failing the
	// whole SOCKS request on the first timeout.
	budget := time.Now().Add(15 * time.Second)
	for attempt := 0; attempt < 3 && ps == nil; attempt++ {
		var stream *smux.Stream
		var err error
		cs, stream, err = c.openPoolStream()
		if err != nil {
			lastErr, lastStg = err, "no session"
			cs = nil
			break
		}
		ps = &progressStream{Stream: stream, cs: cs}
		attemptDeadline := time.Now().Add(4 * time.Second)
		if attemptDeadline.After(budget) {
			attemptDeadline = budget
		}
		_ = ps.SetDeadline(attemptDeadline)
		stage := "write request"
		err = WriteRequest(ps, atyp, addr, port)
		if err == nil {
			stage = "read reply"
			_, err = io.ReadFull(ps, rep[:])
		}
		if err == nil {
			lastStg = ""
			break
		}
		lastErr, lastStg = err, stage
		c.handleSetupError(cs, stage, err)
		cleanupAttempt()
		cs = nil
		if time.Now().After(budget) {
			break
		}
	}
	if ps == nil {
		if lastStg == "no session" {
			c.logger.Printf("socks: no healthy tunnel session: %v", lastErr)
			writeSocksReply(local, 0x01) // general failure: tunnel not connected yet
		} else {
			writeSocksReply(local, 0x05) // stream setup failed on all tried sessions
		}
		return
	}
	if rep[0] != ReplyOK {
		writeSocksReply(local, 0x05) // target refused by server, session is healthy
		return
	}
	cs.touch()
	_ = ps.SetDeadline(time.Time{})
	if err := writeSocksReply(local, 0x00); err != nil {
		return
	}

	_ = local.SetDeadline(time.Time{})
	Relay(&bufferedConn{Conn: local, r: br}, ps)
}

// handleSetupError records diagnostics when stream setup times out and marks
// the session unhealthy so it is no longer assigned new streams.
func (c *Client) handleSetupError(cs *clientSession, stage string, err error) {
	var ne net.Error
	timeout := errors.As(err, &ne) && ne.Timeout()
	reason := fmt.Sprintf("stream setup %s failed: %v", stage, err)
	c.logger.Printf("session[%d] %s (timeout=%t)", cs.id, reason, timeout)
	if timeout {
		c.dumpDiagnostics(fmt.Sprintf("session[%d] %s", cs.id, reason))
		cs.markUnhealthy(reason)
	} else if cs.d.sm.IsClosed() {
		cs.markUnhealthy(reason)
	}
}

func writeSocksReply(w io.Writer, code byte) error {
	_, err := w.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}
