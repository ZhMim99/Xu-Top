package faketcp

import (
	"testing"
	"time"
)

// TestRateLimiterThroughputMatchesRate verifies the batching wake-ups in
// Wait do not leave a configured rate badly underutilised.
func TestRateLimiterThroughputMatchesRate(t *testing.T) {
	const (
		rate     = 2_500_000 // bytes/s (20 Mbps)
		segBytes = 1240      // FakeTCP payload + IPv4/IPv6 header charge
		calls    = 400
	)
	lim := NewRateLimiter(rate)
	start := time.Now()
	for i := 0; i < calls; i++ {
		lim.Wait(segBytes)
	}
	elapsed := time.Since(start)
	want := time.Duration(float64(calls*segBytes) / float64(rate) * float64(time.Second))
	// Initial burst is 5 ms and timer overshoot is small; allow generous CI noise.
	if elapsed < want*3/4 {
		t.Fatalf("%d x %d bytes at %d B/s took %v, want >= %v (too fast)", calls, segBytes, rate, elapsed, want*3/4)
	}
	if elapsed > want*2 {
		t.Fatalf("%d x %d bytes at %d B/s took %v, want <= %v (rate underutilised)", calls, segBytes, rate, elapsed, want*2)
	}
}
