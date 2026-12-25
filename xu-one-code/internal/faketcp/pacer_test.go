package faketcp

import (
	"sync"
	"testing"
	"time"
)

// TestRateLimiterPacing checks the shared token bucket paces bytes at the
// configured rate: the initial burst is at most 5 ms worth of wire bytes, then
// each additional byte waits for its slot.
func TestRateLimiterPacing(t *testing.T) {
	lim := NewRateLimiter(10000) // 10 000 B/s, burst = 50 bytes (5 ms)
	start := time.Now()
	for i := 0; i < 5; i++ {
		lim.Wait(100)
	}
	elapsed := time.Since(start)
	// 500 bytes at 10 000 B/s: 50 B initial burst, remaining 450 B = 45 ms.
	if elapsed < 35*time.Millisecond {
		t.Fatalf("limiter too fast: 500 bytes at 10kB/s took %v, want >= 35ms", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("limiter too slow: took %v", elapsed)
	}
}

// TestRateLimiterDisabled checks that a nil / zero-rate limiter never blocks.
func TestRateLimiterDisabled(t *testing.T) {
	var nilLim *RateLimiter
	if nilLim != nil {
		t.Fatal("nil limiter")
	}
	start := time.Now()
	for i := 0; i < 1000; i++ {
		nilLim.Wait(1400)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("disabled limiter blocked for %v", d)
	}
}

// TestRateLimiterSharedAcrossCallers checks two concurrent sessions sharing
// one bucket cannot each spend the same burst/tokens: their combined wait must
// cover the combined byte count at the configured rate.
func TestRateLimiterSharedAcrossCallers(t *testing.T) {
	lim := NewRateLimiter(20000) // 20 000 B/s, burst = 100 bytes
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 2 x 400 bytes = 800 B; 100 B burst, remaining 700 B = 35 ms.
			lim.Wait(400)
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	if elapsed < 25*time.Millisecond {
		t.Fatalf("shared limiter too fast: 800 bytes at 20kB/s took %v, want >= 25ms", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("shared limiter too slow: took %v", elapsed)
	}
}

// TestRateLimiterBurstCapped checks a long idle period refills only up to the
// 5 ms burst allowance, not the entire idle-period worth of tokens.
func TestRateLimiterBurstCapped(t *testing.T) {
	lim := NewRateLimiter(10000) // burst = 50 bytes
	lim.Wait(500)                // ~45 ms
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	lim.Wait(500)
	elapsed := time.Since(start)
	// If idle tokens accumulated unbounded (1000 B), this would be instant.
	// With a 50 B cap it takes another ~45 ms.
	if elapsed < 30*time.Millisecond {
		t.Fatalf("burst was not capped: second 500 B wait only took %v", elapsed)
	}
}

// TestSetSendRateOnConn checks the PacketConn-level knob (0 disables, >0 sets
// the private rate limiter) without touching the network backend.
func TestSetSendRateOnConn(t *testing.T) {
	c := &PacketConn{}
	c.SetSendRate(25000)
	c.limiterMu.RLock()
	lim := c.limiter
	c.limiterMu.RUnlock()
	if lim == nil || lim.rate != 25000 {
		t.Fatalf("limiter = %v, want rate 25000", lim)
	}
	c.SetSendRate(0)
	c.limiterMu.RLock()
	lim = c.limiter
	c.limiterMu.RUnlock()
	if lim != nil {
		t.Fatal("limiter not cleared after disable")
	}
}
