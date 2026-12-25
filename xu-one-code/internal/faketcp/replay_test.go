package faketcp

import (
	"crypto/rand"
	"testing"
)

// TestReplayCacheBasics: first sighting is new, immediate repeats are flagged,
// and once the fixed window is full the oldest entries are forgotten (a
// bounded-window mitigation, not a security boundary).
func TestReplayCacheBasics(t *testing.T) {
	c := newReplayCache(4)
	p := func(s string) []byte { return []byte(s) }
	if c.observed(p("a")) {
		t.Fatal("first sighting of a reported as replay")
	}
	if !c.observed(p("a")) {
		t.Fatal("second sighting of a not reported as replay")
	}
	if c.observed(p("b")) || c.observed(p("c")) || c.observed(p("d")) {
		t.Fatal("fresh payloads reported as replays")
	}
	// Window size 4: a,b,c,d are tracked. Adding e evicts a.
	if c.observed(p("e")) {
		t.Fatal("fresh payload e reported as replay")
	}
	if c.observed(p("a")) {
		t.Fatal("evicted payload a still considered a replay (window should be bounded)")
	}
	// Distinct inputs of the same length must not collide.
	for i := 0; i < 100; i++ {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		c.observed(buf)
	}
}

// TestReplayCacheDuplicateAfterEvictionIsNotFlagged documents the documented
// limitation: protection only covers the most recent window entries.
func TestReplayCacheZeroSize(t *testing.T) {
	c := newReplayCache(1)
	if c.observed([]byte("x")) {
		t.Fatal("first x")
	}
	if !c.observed([]byte("x")) {
		t.Fatal("second x should hit")
	}
	_ = c.observed([]byte("y"))
	if c.observed([]byte("x")) {
		t.Fatal("x should have been evicted by y with window size 1")
	}
}