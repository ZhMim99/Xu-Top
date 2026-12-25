// Package tunnel implements the Xu-One proxy: a SOCKS5 listener on the client,
// tunnelled through KCP (stream mode) over FakeTCP, wrapped in TLS 1.3 with
// pinned mutual certificates and multiplexed with smux.
package tunnel

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// DefaultMTU is the KCP MTU. The FakeTCP transport carries up to
	// faketcp.MaxPayload (1440) bytes per segment, so 1200 leaves room for
	// KCP/FEC headers and stays below the IPv6 minimum-link MTU (1280).
	DefaultMTU = 1200
	// DefaultSocksListen is where the client exposes a local SOCKS5 proxy.
	DefaultSocksListen = "127.0.0.1:1080"
	// DefaultServerPort is the default fake-TCP port the server listens on.
	DefaultServerPort = 4000
	// DefaultMaxSessions bounds concurrent KCP sessions on the server.
	DefaultMaxSessions = 64

	// DefaultFECData / DefaultFECParity enable Reed-Solomon FEC in kcp-go:
	// every DefaultFECData data packets are followed by DefaultFECParity
	// parity packets, so up to DefaultFECParity losses per block are
	// recovered without a retransmission round trip. Both ends MUST use the
	// same values (kcp-go carries no FEC negotiation).
	DefaultFECData   = 10
	DefaultFECParity = 3

	// DefaultKCPWindow is the legacy KCP send/receive window in segments.
	// New configs can set kcp_send_window and kcp_recv_window independently;
	// either zero value falls back to kcp_window.
	DefaultKCPWindow = 4096
	// DefaultKCPSendWindow caps how many unacknowledged segments the sender
	// may keep in flight. It bounds the amount of data already committed to the
	// single ordered KCP stream (avoiding a multi-megabyte backlog ahead of a
	// new stream after a bulk stream is closed). v0.3.3 raises it from 1024 to
	// 1536 after real-line AWS benchmarks: 1024 capped single-stream throughput
	// near 117 Mbps (72% of the reference), while 1536 reached >=99% on the
	// same line; the server-side shared window budget still divides this base
	// window across concurrently active sessions to keep seek/new-stream
	// latency bounded.
	DefaultKCPSendWindow = 1024
	// DefaultKCPRecvWindow is the receiver's advertised KCP window; it should
	// be large enough to cover the link BDP.
	DefaultKCPRecvWindow = 4096

	// DefaultSessionPool is the number of independent FakeTCP+KCP+smux
	// sessions the client keeps open. New SOCKS5 streams are assigned to the
	// healthy session with the least backlog, so a closing bulk stream on one
	// session cannot block new connections assigned to another.
	DefaultSessionPool = 4
	MinSessionPool     = 1
	MaxSessionPool     = 8
)

// normalizeFEC validates the FEC shard settings. Zero/zero means "not set in
// the config file, use the defaults". A parity of 0 with data >= 1 disables
// FEC explicitly. Otherwise both must be positive and their sum must not
// exceed 256 (reedsolomon's limit).
func normalizeFEC(data, parity int) (int, int, error) {
	if data == 0 && parity == 0 {
		return DefaultFECData, DefaultFECParity, nil
	}
	if data < 0 || parity < 0 {
		return 0, 0, fmt.Errorf("config: fec_data %d / fec_parity %d must not be negative", data, parity)
	}
	if parity == 0 {
		return 1, 0, nil // kcp-go: parityShards <= 0 turns FEC off
	}
	if data <= 0 {
		return 0, 0, fmt.Errorf("config: fec_data %d is invalid with fec_parity %d", data, parity)
	}
	if data+parity > 256 {
		return 0, 0, fmt.Errorf("config: fec_data+fec_parity = %d exceeds 256", data+parity)
	}
	return data, parity, nil
}

// normalizeKCPWindow fills the default and validates the KCP window.
func normalizeKCPWindow(w int) (int, error) {
	if w == 0 {
		return DefaultKCPWindow, nil
	}
	if w < 16 || w > 65535 {
		return 0, fmt.Errorf("config: kcp_window %d out of range 16..65535", w)
	}
	return w, nil
}

// normalizeKCPWindows validates the legacy combined window plus the optional
// split send/receive windows. Zero send/recv values fall back to kcp_window.
func normalizeKCPWindows(kcpWindow, sendWindow, recvWindow int) (int, int, int, error) {
	var err error
	if kcpWindow, err = normalizeKCPWindow(kcpWindow); err != nil {
		return 0, 0, 0, err
	}
	if sendWindow == 0 {
		// Existing configs only have kcp_window (usually 4096). Give them the
		// new smaller default send window automatically, while preserving an
		// explicitly customized legacy kcp_window for both directions.
		if kcpWindow == DefaultKCPWindow {
			sendWindow = DefaultKCPSendWindow
		} else {
			sendWindow = kcpWindow
		}
	}
	if recvWindow == 0 {
		recvWindow = kcpWindow
	}
	if sendWindow < 16 || sendWindow > 65535 {
		return 0, 0, 0, fmt.Errorf("config: kcp_send_window %d out of range 16..65535", sendWindow)
	}
	if recvWindow < 16 || recvWindow > 65535 {
		return 0, 0, 0, fmt.Errorf("config: kcp_recv_window %d out of range 16..65535", recvWindow)
	}
	return kcpWindow, sendWindow, recvWindow, nil
}

// normalizeTxRate validates tx_rate_kbps (kilobits per second, 0 = unlimited).
func normalizeTxRate(kbps int) (int, error) {
	if kbps < 0 {
		return 0, fmt.Errorf("config: tx_rate_kbps %d must not be negative", kbps)
	}
	return kbps, nil
}

// txBytesPerSec converts tx_rate_kbps (kilobits/s) to bytes/s (1 kbit = 1000 bit).
func txBytesPerSec(kbps int) int64 { return int64(kbps) * 1000 / 8 }

// ClientConfig is the client's config.json and the payload of the install
// bundle printed by the server installer.
type ClientConfig struct {
	Server        string `json:"server"`                    // host:port of the fake-TCP server, e.g. "[2407:d840:21:114:514::60]:4000"
	CertPin       string `json:"cert_pin"`                  // base64(SHA-256(DER(server certificate)))
	ClientCert    string `json:"client_cert"`               // PEM
	ClientKey     string `json:"client_key"`                // PEM (PKCS#8 private key)
	SocksListen   string `json:"socks_listen"`              // default 127.0.0.1:1080
	MTU           int    `json:"mtu"`                       // KCP MTU, default 1200
	FECData       int    `json:"fec_data"`                  // KCP FEC data shards, default 10 (parity 0 disables FEC)
	FECParity     int    `json:"fec_parity"`                // KCP FEC parity shards, default 3
	AutoFEC       *bool  `json:"auto_fec,omitempty"`        // adaptive parity pruning (default true; explicit false disables)
	KCPWindow     int    `json:"kcp_window"`                // legacy combined KCP window in segments, default 4096 (fallback for the two below)
	KCPSendWindow int    `json:"kcp_send_window,omitempty"` // KCP send window in segments, 0 = use kcp_window; smaller values bound sender backlog
	KCPRecvWindow int    `json:"kcp_recv_window,omitempty"` // KCP receive window in segments, 0 = use kcp_window
	TxRateKBps    int    `json:"tx_rate_kbps"`              // client->server pacing in kbit/s, 0 = unlimited
	SessionPool   int    `json:"session_pool,omitempty"`    // independent client tunnel sessions, default 4, range 1..8
	PSK           string `json:"psk"`                       // base64 32-byte pre-shared key (required; KCP AEAD + SYN pre-auth)
}

// Normalize validates the config and fills defaults.
func (c *ClientConfig) Normalize() error {
	c.Server = strings.TrimSpace(c.Server)
	switch {
	case c.Server == "":
		return errors.New("config: server is empty")
	case c.CertPin == "":
		return errors.New("config: cert_pin is empty")
	case c.ClientCert == "" || c.ClientKey == "":
		return errors.New("config: client_cert / client_key is empty")
	}
	c.PSK = strings.TrimSpace(c.PSK)
	if err := ValidatePSK(c.PSK); err != nil {
		return err
	}
	if c.SocksListen == "" {
		c.SocksListen = DefaultSocksListen
	}
	if c.MTU == 0 {
		c.MTU = DefaultMTU
	}
	if c.MTU < 576 || c.MTU > faketcpMaxPayloadLimit {
		return fmt.Errorf("config: mtu %d out of range 576..%d", c.MTU, faketcpMaxPayloadLimit)
	}
	var err error
	if c.FECData, c.FECParity, err = normalizeFEC(c.FECData, c.FECParity); err != nil {
		return err
	}
	if c.KCPWindow, c.KCPSendWindow, c.KCPRecvWindow, err = normalizeKCPWindows(c.KCPWindow, c.KCPSendWindow, c.KCPRecvWindow); err != nil {
		return err
	}
	if c.TxRateKBps, err = normalizeTxRate(c.TxRateKBps); err != nil {
		return err
	}
	if c.SessionPool == 0 {
		c.SessionPool = DefaultSessionPool
	}
	if c.SessionPool < MinSessionPool || c.SessionPool > MaxSessionPool {
		return fmt.Errorf("config: session_pool %d out of range %d..%d", c.SessionPool, MinSessionPool, MaxSessionPool)
	}
	return nil
}

// faketcpMaxPayloadLimit mirrors faketcp.MaxPayload so config does not need to
// import the faketcp package.
const faketcpMaxPayloadLimit = 1440

// EncodeBundle packs the config into a URL-safe base64 string that can be
// pasted into the Windows installer (-Bundle).
func (c ClientConfig) EncodeBundle() (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeBundle unpacks a string produced by EncodeBundle.
func DecodeBundle(s string) (ClientConfig, error) {
	var c ClientConfig
	s = strings.TrimSpace(s)
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		if raw2, err2 := base64.StdEncoding.DecodeString(s); err2 == nil {
			raw = raw2
		} else {
			return c, fmt.Errorf("config: bundle is not valid base64: %w", err)
		}
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("config: bundle is not valid JSON: %w", err)
	}
	return c, c.Normalize()
}

// ServerConfig is the server's /etc/xu-one/config.json.
type ServerConfig struct {
	Listen        string `json:"listen"`                    // local IP to bind the raw socket to; empty = auto-detect a global unicast address
	Port          int    `json:"port"`                      // fake-TCP port, default 4000
	CertFile      string `json:"cert_file"`                 // PEM server certificate
	KeyFile       string `json:"key_file"`                  // PEM PKCS#8 server private key
	ClientPin     string `json:"client_pin"`                // base64(SHA-256(DER(client certificate)))
	MTU           int    `json:"mtu"`                       // KCP MTU, default 1200
	MaxSessions   int    `json:"max_sessions"`              // concurrent KCP sessions, default 64
	FECData       int    `json:"fec_data"`                  // KCP FEC data shards, default 10 (must match the client; parity 0 disables FEC)
	FECParity     int    `json:"fec_parity"`                // KCP FEC parity shards, default 3 (must match the client)
	AutoFEC       *bool  `json:"auto_fec,omitempty"`        // adaptive parity pruning (default true; explicit false disables)
	KCPWindow     int    `json:"kcp_window"`                // legacy combined KCP window in segments, default 4096 (fallback for the two below)
	KCPSendWindow int    `json:"kcp_send_window,omitempty"` // KCP send window in segments, 0 = use kcp_window; smaller values bound sender backlog
	KCPRecvWindow int    `json:"kcp_recv_window,omitempty"` // KCP receive window in segments, 0 = use kcp_window
	TxRateKBps    int    `json:"tx_rate_kbps"`              // server->client pacing in kbit/s, 0 = unlimited
	// PostLimiterCatchupMs enables actual-elapsed catch-up on the post-KCP
	// limiter for this many milliseconds; 0 (default) disables catch-up.
	PostLimiterCatchupMs int    `json:"post_limiter_catchup_ms,omitempty"`
	PSK                  string `json:"psk"` // base64 32-byte pre-shared key (required; KCP AEAD + SYN pre-auth)

	// InflightBudget enables per-client demand-aware KCP send-window budgeting
	// across all sessions of the same client. Default false (legacy fixed
	// per-session kcp_send_window behavior).
	InflightBudget       bool    `json:"inflight_budget,omitempty"`
	InflightBudgetAlpha  float64 `json:"inflight_budget_alpha,omitempty"`  // BDP headroom factor, default 0.95
	InflightBudgetGlobal int     `json:"inflight_budget_global,omitempty"` // server-wide total budget in segments, default 4096
	InflightIdleWindow   int     `json:"inflight_idle_window,omitempty"`   // window held by an idle session, default 32
}

// Normalize validates the config and fills defaults.
func (c *ServerConfig) Normalize() error {
	c.Listen = strings.TrimSpace(c.Listen)
	if c.Port == 0 {
		c.Port = DefaultServerPort
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("config: port %d out of range", c.Port)
	}
	if c.CertFile == "" || c.KeyFile == "" {
		return errors.New("config: cert_file / key_file is empty")
	}
	if c.ClientPin == "" {
		return errors.New("config: client_pin is empty")
	}
	c.PSK = strings.TrimSpace(c.PSK)
	if err := ValidatePSK(c.PSK); err != nil {
		return err
	}
	if c.MTU == 0 {
		c.MTU = DefaultMTU
	}
	if c.MTU < 576 || c.MTU > faketcpMaxPayloadLimit {
		return fmt.Errorf("config: mtu %d out of range 576..%d", c.MTU, faketcpMaxPayloadLimit)
	}
	if c.MaxSessions == 0 {
		c.MaxSessions = DefaultMaxSessions
	}
	if c.MaxSessions < 0 {
		return errors.New("config: max_sessions must be positive")
	}
	var err error
	if c.FECData, c.FECParity, err = normalizeFEC(c.FECData, c.FECParity); err != nil {
		return err
	}
	if c.KCPWindow, c.KCPSendWindow, c.KCPRecvWindow, err = normalizeKCPWindows(c.KCPWindow, c.KCPSendWindow, c.KCPRecvWindow); err != nil {
		return err
	}
	if c.TxRateKBps, err = normalizeTxRate(c.TxRateKBps); err != nil {
		return err
	}
	if c.PostLimiterCatchupMs < 0 || c.PostLimiterCatchupMs > 100 {
		return fmt.Errorf("config: post_limiter_catchup_ms %d out of range 0..100", c.PostLimiterCatchupMs)
	}
	if c.InflightBudgetAlpha == 0 {
		c.InflightBudgetAlpha = 0.95
	}
	if c.InflightBudgetGlobal == 0 {
		c.InflightBudgetGlobal = 4096
	}
	if c.InflightIdleWindow == 0 {
		c.InflightIdleWindow = 32
	}
	if c.InflightBudget {
		if c.InflightBudgetAlpha < 0.1 || c.InflightBudgetAlpha > 3.0 {
			return fmt.Errorf("config: inflight_budget_alpha %.2f out of range 0.1..3.0", c.InflightBudgetAlpha)
		}
		if c.InflightBudgetGlobal < 256 || c.InflightBudgetGlobal > 65535 {
			return fmt.Errorf("config: inflight_budget_global %d out of range 256..65535", c.InflightBudgetGlobal)
		}
		if c.InflightIdleWindow < 16 || c.InflightIdleWindow >= c.InflightBudgetGlobal {
			return fmt.Errorf("config: inflight_idle_window %d out of range 16..%d", c.InflightIdleWindow, c.InflightBudgetGlobal-1)
		}
	}
	return nil
}
