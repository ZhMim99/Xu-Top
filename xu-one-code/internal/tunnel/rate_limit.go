package tunnel

import (
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

// clientKey groups sessions belonging to the same client. IPv4 clients are
// grouped by address; IPv6 clients are grouped by /64, because a client may
// use multiple addresses inside its delegated prefix.
func clientKey(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return "v4:" + hex.EncodeToString(v4)
	}
	v6 := ip.To16()
	if v6 == nil {
		return host
	}
	return "v6:" + hex.EncodeToString(v6[:8])
}

type sharedLimiterEntry struct {
	limiter *faketcp.RateLimiter
	shape   *faketcp.RateLimiter
	refs    int
}

// prePacerRatio leaves headroom below the exact FakeTCP wire limiter so the
// pre-KCP shaper (which cannot see retransmissions) never builds a backlog in
// the post-KCP pacer queue. The post-KCP limiter remains the hard wire cap.
const prePacerRatio = 9.0 / 10.0

// clientRateLimiters owns one token bucket per client key and shares it across
// every session of that client. All outgoing FakeTCP segments (application
// data, FEC parity and KCP retransmissions) are charged against that bucket,
// so the configured tx_rate_kbps bounds the client's aggregate wire rate
// rather than each session separately.
type clientRateLimiters struct {
	bytesPerSec   int64
	catchupWindow time.Duration
	mu            sync.Mutex
	entries       map[string]*sharedLimiterEntry
}

func newClientRateLimiters(bytesPerSec int64) *clientRateLimiters {
	return newClientRateLimitersWithCatchup(bytesPerSec, 0)
}

func newClientRateLimitersWithCatchup(bytesPerSec int64, catchupWindow time.Duration) *clientRateLimiters {
	if bytesPerSec <= 0 {
		return nil
	}
	return &clientRateLimiters{
		bytesPerSec:   bytesPerSec,
		catchupWindow: catchupWindow,
		entries:       make(map[string]*sharedLimiterEntry),
	}
}

func experimentBurstWindow() time.Duration {
	if v := os.Getenv("XU_TEST_BURST_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return time.Millisecond
}

func experimentDisableShape() bool {
	return os.Getenv("XU_TEST_DISABLE_SHAPE") != ""
}

// acquire registers one session for addr's client key and returns the key to
// pass to release. It returns "" when rate limiting is disabled (nil receiver).
func (m *clientRateLimiters) acquire(addr net.Addr) string {
	if m == nil {
		return ""
	}
	key := clientKey(addr)
	m.mu.Lock()
	e := m.entries[key]
	if e == nil {
		burstWin := experimentBurstWindow()
		var shape *faketcp.RateLimiter
		if !experimentDisableShape() {
			shapeRate := int64(float64(m.bytesPerSec) * prePacerRatio)
			shape = faketcp.NewRateLimiterWithBurstWindow(shapeRate, burstWin)
		}
		e = &sharedLimiterEntry{
			limiter: faketcp.NewRateLimiterWithCatchup(m.bytesPerSec, burstWin, m.catchupWindow),
			shape:   shape,
		}
		m.entries[key] = e
	}
	e.refs++
	m.mu.Unlock()
	return key
}

// release drops one session reference and deletes the bucket when the last
// session for that client key is gone.
func (m *clientRateLimiters) release(key string) {
	if m == nil || key == "" {
		return
	}
	m.mu.Lock()
	if e := m.entries[key]; e != nil {
		e.refs--
		if e.refs <= 0 {
			delete(m.entries, key)
		}
	}
	m.mu.Unlock()
}

// shape returns the pre-KCP smoothing bucket for key (nil when disabled).
func (m *clientRateLimiters) shape(key string) *faketcp.RateLimiter {
	if m == nil || key == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil {
		return e.shape
	}
	return nil
}

// forAddr is called from the FakeTCP pacing goroutine for each outgoing
// segment; it returns the client's shared bucket (or nil if pacing is off).
func (m *clientRateLimiters) forAddr(addr net.Addr) *faketcp.RateLimiter {
	if m == nil {
		return nil
	}
	key := clientKey(addr)
	m.mu.Lock()
	e := m.entries[key]
	var lim *faketcp.RateLimiter
	if e != nil {
		lim = e.limiter
	}
	m.mu.Unlock()
	return lim
}

// limiterEntryStats is a diagnostic copy of one client's two buckets:
// limiter is the post-KCP wire cap, shape is the pre-KCP smoothing bucket.
type limiterEntryStats struct {
	Key     string
	Limiter faketcp.RateLimiterStats
	Shape   faketcp.RateLimiterStats
}

// snapshot copies the current diagnostic counters for all active clients.
func (m *clientRateLimiters) snapshot() []limiterEntryStats {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	entries := make([]*sharedLimiterEntry, 0, len(m.entries))
	keys := make([]string, 0, len(m.entries))
	for k, e := range m.entries {
		keys = append(keys, k)
		entries = append(entries, e)
	}
	m.mu.Unlock()
	out := make([]limiterEntryStats, 0, len(entries))
	for i, e := range entries {
		out = append(out, limiterEntryStats{
			Key:     keys[i],
			Limiter: e.limiter.Snapshot(),
			Shape:   e.shape.Snapshot(),
		})
	}
	return out
}
