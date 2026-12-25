package faketcp

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// rateLimiterBurstWindow is the maximum burst a shared token bucket may
// accumulate: at most 1 ms worth of wire bytes. A short idle period therefore
// cannot turn into a large burst on the wire. (At 360 Mbps a 5 ms bucket
// releases ~225 KiB at once, which overflows shallow buffers on the path and
// caused ~17% retransmissions in real AWS tests; 1 ms releases ~45 KiB.)
const rateLimiterBurstWindow = time.Millisecond

// RateLimiter is a token bucket shared by all sessions of one client (or by
// one PacketConn when SetSendRate is used directly). Callers charge the full
// FakeTCP segment size (payload including KCP/AEAD/FEC headers plus IP/TCP
// overhead) so the limit covers application data, FEC parity and KCP
// retransmissions alike.
//
// Wait may be called concurrently. Reservations are serialized under the
// mutex: if tokens are insufficient, the caller's sleep deadline is placed
// after all previously reserved transmissions, so concurrent sessions cannot
// each wake up with the same tokens and exceed the rate.
type RateLimiter struct {
	mu            sync.Mutex
	rate          float64 // bytes per second
	burst         float64 // token bucket capacity in bytes (rate * 1ms)
	catchup       float64 // max oversleep catch-up credit in bytes (0 = legacy path)
	catchupWindow time.Duration
	tokens        float64
	last          time.Time // bucket timestamp; may be in the future while reservations are pending

	// Diagnostic counters (atomic so Snapshot can be called without taking the
	// pacing mutex). allowedBytes counts wire bytes after the pacing wait; it
	// is the amount actually released by this bucket. waitNanos is actual sleep
	// time; reqWaitNanos is the sleep duration requested by the schedule.
	allowedBytes       atomic.Uint64
	waitNanos          atomic.Uint64
	reqWaitNanos       atomic.Uint64
	waitCalls          atomic.Uint64
	throttledCalls     atomic.Uint64
	maxReqWaitNanos    atomic.Uint64
	maxActualWaitNanos atomic.Uint64
}

// RateLimiterStats is a point-in-time diagnostic snapshot of a token bucket.
type RateLimiterStats struct {
	RateBytesPerSec    float64
	BurstBytes         float64
	CatchupBytes       float64
	AllowedBytes       uint64
	WaitNanos          uint64 // actual time spent sleeping (requested > 0 calls)
	ReqWaitNanos       uint64 // requested sleep duration
	WaitCalls          uint64
	ThrottledCalls     uint64
	MaxReqWaitNanos    uint64
	MaxActualWaitNanos uint64
}

// Snapshot reports cumulative counters without blocking pacing.
func (l *RateLimiter) Snapshot() RateLimiterStats {
	if l == nil {
		return RateLimiterStats{}
	}
	return RateLimiterStats{
		RateBytesPerSec:    l.rate,
		BurstBytes:         l.burst,
		CatchupBytes:       l.catchup,
		AllowedBytes:       l.allowedBytes.Load(),
		WaitNanos:          l.waitNanos.Load(),
		ReqWaitNanos:       l.reqWaitNanos.Load(),
		WaitCalls:          l.waitCalls.Load(),
		ThrottledCalls:     l.throttledCalls.Load(),
		MaxReqWaitNanos:    l.maxReqWaitNanos.Load(),
		MaxActualWaitNanos: l.maxActualWaitNanos.Load(),
	}
}

// NewRateLimiter creates a token bucket limited to bytesPerSec bytes per
// second with a burst of at most 1 ms (production default). A non-positive
// rate returns nil, which disables pacing.
func NewRateLimiter(bytesPerSec int64) *RateLimiter {
	return NewRateLimiterWithBurstWindow(bytesPerSec, rateLimiterBurstWindow)
}

// NewRateLimiterWithBurstWindow is the diagnostic/experiment variant of
// NewRateLimiter that sets the token-bucket burst window explicitly.
func NewRateLimiterWithBurstWindow(bytesPerSec int64, burstWindow time.Duration) *RateLimiter {
	if bytesPerSec <= 0 {
		return nil
	}
	if burstWindow <= 0 {
		burstWindow = rateLimiterBurstWindow
	}
	rate := float64(bytesPerSec)
	return &RateLimiter{
		rate:  rate,
		burst: math.Max(1, rate*burstWindow.Seconds()),
	}
}

// NewRateLimiterWithCatchup enables actual-elapsed accounting for a post-KCP
// limiter: when time.Sleep overshoots its requested deadline, the extra
// elapsed time is credited back as tokens for the next call, capped at
// catchupWindow worth of bytes per wake. Idle gaps reset the bucket to burst,
// so long idle periods never accumulate catch-up credit.
func NewRateLimiterWithCatchup(bytesPerSec int64, burstWindow, catchupWindow time.Duration) *RateLimiter {
	l := NewRateLimiterWithBurstWindow(bytesPerSec, burstWindow)
	if l == nil {
		return nil
	}
	if catchupWindow > 0 {
		l.catchupWindow = catchupWindow
		l.catchup = l.rate * catchupWindow.Seconds()
	}
	return l
}

// Wait blocks until n wire bytes fit in the bucket. A nil receiver never
// blocks. The first call starts with a full burst allowance.
//
// To avoid sleeping once per segment (Go timers add noticeable overshoot to
// sub-millisecond sleeps, which would leave high-rate links underutilised),
// an under-budget caller waits until the bucket is refilled to its 5 ms burst
// allowance and then consumes n from that batch. The average rate remains
// rate bytes/s and no burst ever exceeds the 5 ms bucket capacity.
func (l *RateLimiter) Wait(n int) {
	if l == nil || l.rate <= 0 || n <= 0 {
		return
	}
	if l.catchup > 0 {
		l.waitWithCatchup(n)
		return
	}
	l.mu.Lock()
	now := time.Now()
	if l.last.IsZero() {
		l.tokens = l.burst
		l.last = now
	} else if now.After(l.last) {
		elapsed := now.Sub(l.last).Seconds()
		l.tokens = math.Min(l.burst, l.tokens+elapsed*l.rate)
		l.last = now
	}
	// tokens is the bucket level at time l.last (which may be in the future
	// when earlier callers already reserved a batch wake-up). target is when
	// this caller's bytes become available.
	base := l.last
	target := base
	need := float64(n)
	switch {
	case l.tokens >= need:
		l.tokens -= need
	case need <= l.burst:
		// Wait for a full bucket refill, then take just this request; the
		// remainder becomes the burst available to following callers.
		deficit := l.burst - l.tokens
		target = base.Add(time.Duration(deficit / l.rate * float64(time.Second)))
		l.tokens = l.burst - need
		l.last = target
	default:
		// A single segment larger than the 5 ms burst capacity (only possible
		// on very low rates): wait directly for enough tokens to cover it.
		deficit := need - l.tokens
		target = base.Add(time.Duration(deficit / l.rate * float64(time.Second)))
		l.tokens = 0
		l.last = target
	}
	wait := target.Sub(now)
	l.mu.Unlock()
	var waited time.Duration
	if wait > 0 {
		start := time.Now()
		time.Sleep(wait)
		waited = time.Since(start)
	}
	l.waitCalls.Add(1)
	l.allowedBytes.Add(uint64(n))
	if wait > 0 {
		l.throttledCalls.Add(1)
		l.reqWaitNanos.Add(uint64(wait))
		l.waitNanos.Add(uint64(waited))
		noteMax(&l.maxReqWaitNanos, uint64(wait))
		noteMax(&l.maxActualWaitNanos, uint64(waited))
	}
}

func (l *RateLimiter) waitWithCatchup(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.last.IsZero() {
		l.tokens = l.burst
		l.last = now
	} else if now.After(l.last) {
		elapsed := now.Sub(l.last)
		limit := l.burst
		if elapsed < l.catchupWindow {
			limit = l.burst + l.catchup
		}
		l.tokens = math.Min(limit, l.tokens+elapsed.Seconds()*l.rate)
		l.last = now
	}
	need := float64(n)
	var wait, actual time.Duration
	if l.tokens < need {
		deficit := need - l.tokens
		wait = time.Duration(deficit / l.rate * float64(time.Second))
		start := time.Now()
		time.Sleep(wait)
		actual = time.Since(start)
		// Account actual elapsed time, not the requested sleep. Any oversleep
		// becomes credit for the next call, but never more than catch-up cap.
		l.tokens = math.Min(l.catchup, l.tokens+actual.Seconds()*l.rate-need)
		if l.tokens < 0 {
			l.tokens = 0
		}
		l.last = time.Now()
	} else {
		l.tokens -= need
		l.last = now
	}
	l.waitCalls.Add(1)
	l.allowedBytes.Add(uint64(n))
	if wait > 0 {
		l.throttledCalls.Add(1)
		l.reqWaitNanos.Add(uint64(wait))
		l.waitNanos.Add(uint64(actual))
		noteMax(&l.maxReqWaitNanos, uint64(wait))
		noteMax(&l.maxActualWaitNanos, uint64(actual))
	}
}

func noteMax(dst *atomic.Uint64, v uint64) {
	for {
		old := dst.Load()
		if v <= old || dst.CompareAndSwap(old, v) {
			return
		}
	}
}
