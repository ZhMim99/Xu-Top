package tunnel

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSlotSess mimics a server session handler: Close() unblocks the handler
// which then calls release exactly once.
type fakeSlotSess struct {
	id       string
	slots    *sessionSlots
	closed   atomic.Bool
	once     sync.Once
	released atomic.Bool
}

func (f *fakeSlotSess) Close() error {
	f.closed.Store(true)
	f.once.Do(func() {
		go func() {
			time.Sleep(5 * time.Millisecond) // simulate handler unwind
			f.released.Store(true)
			f.slots.release(f)
		}()
	})
	return nil
}

// TestSlotsEvictsOldestPending: with the limit reached, a new session evicts
// the oldest *unauthenticated* session instead of being rejected.
func TestSlotsEvictsOldestPending(t *testing.T) {
	sl := newSessionSlots(2)
	a := &fakeSlotSess{id: "a", slots: sl}
	b := &fakeSlotSess{id: "b", slots: sl}
	if !sl.acquire(a) || !sl.acquire(b) {
		t.Fatal("acquire failed below the limit")
	}
	if sl.inUse() != 2 {
		t.Fatalf("inUse=%d, want 2", sl.inUse())
	}
	c := &fakeSlotSess{id: "c", slots: sl}
	if !sl.acquire(c) {
		t.Fatal("acquire did not evict pending sessions")
	}
	if !a.closed.Load() {
		t.Fatal("oldest pending session was not evicted")
	}
	if b.closed.Load() || c.closed.Load() {
		t.Fatal("wrong session evicted")
	}
	if sl.inUse() != 2 {
		t.Fatalf("inUse=%d after eviction, want 2", sl.inUse())
	}
	sl.release(b)
	sl.release(c)
}

// TestSlotsAuthenticatedNotEvicted: authenticated sessions are never evicted;
// when all slots hold authenticated sessions acquire fails.
func TestSlotsAuthenticatedNotEvicted(t *testing.T) {
	sl := newSessionSlots(2)
	a := &fakeSlotSess{id: "a", slots: sl}
	b := &fakeSlotSess{id: "b", slots: sl}
	sl.acquire(a)
	sl.acquire(b)
	sl.markAuthenticated(a)
	sl.markAuthenticated(b)
	c := &fakeSlotSess{id: "c", slots: sl}
	if sl.acquire(c) {
		t.Fatal("acquire succeeded although all slots are authenticated")
	}
	if a.closed.Load() || b.closed.Load() || c.closed.Load() {
		t.Fatal("an authenticated session was closed")
	}
	if sl.inUse() != 2 {
		t.Fatalf("inUse=%d, want 2", sl.inUse())
	}
	sl.release(a)
	sl.release(b)
}

// TestSlotsMixedEviction skips authenticated entries and evicts the oldest pending.
func TestSlotsMixedEviction(t *testing.T) {
	sl := newSessionSlots(3)
	a := &fakeSlotSess{id: "a", slots: sl}
	b := &fakeSlotSess{id: "b", slots: sl}
	c := &fakeSlotSess{id: "c", slots: sl}
	sl.acquire(a)
	sl.markAuthenticated(a)
	sl.acquire(b) // oldest pending
	sl.acquire(c) // newer pending
	d := &fakeSlotSess{id: "d", slots: sl}
	if !sl.acquire(d) {
		t.Fatal("acquire failed")
	}
	if a.closed.Load() {
		t.Fatal("authenticated session evicted")
	}
	if !b.closed.Load() || c.closed.Load() {
		t.Fatal("expected oldest pending (b) to be evicted")
	}
	sl.release(a)
	sl.release(c)
	sl.release(d)
}