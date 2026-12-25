package tunnel

import (
	"container/list"
	"sync"
	"time"
)

// sessionCloser is implemented by *kcp.UDPSession. Tests use a fake.
type sessionCloser interface {
	Close() error
}

// evictWait bounds how long acquire waits for an evicted unauthenticated
// session's goroutine to release its slot.
const evictWait = time.Second

// sessionSlots bounds the number of concurrent KCP sessions on the server
// (MaxSessions). Accepted sessions start out "pending" (unauthenticated: TLS
// handshake not finished yet) and are moved out of the pending list by
// markAuthenticated. When the limit is reached, acquire evicts the oldest
// pending session to make room; only when every slot is held by an
// authenticated session is the new one rejected.
type sessionSlots struct {
	max int
	sem chan struct{}

	mu      sync.Mutex
	pending map[sessionCloser]*list.Element
	order   *list.List // pending sessions in accept order (oldest at front)
}

func newSessionSlots(max int) *sessionSlots {
	return &sessionSlots{
		max:     max,
		sem:     make(chan struct{}, max),
		pending: make(map[sessionCloser]*list.Element),
		order:   list.New(),
	}
}

func (p *sessionSlots) addPendingLocked(sess sessionCloser) {
	p.pending[sess] = p.order.PushBack(sess)
}

func (p *sessionSlots) removePendingLocked(sess sessionCloser) {
	if el, ok := p.pending[sess]; ok {
		p.order.Remove(el)
		delete(p.pending, sess)
	}
}

// acquire takes a slot for sess and registers it as pending. If all slots are
// busy it closes the oldest pending (unauthenticated) session and waits up to
// evictWait for its goroutine to call release. It returns false when every
// slot is held by an authenticated session.
func (p *sessionSlots) acquire(sess sessionCloser) bool {
	p.mu.Lock()
	select {
	case p.sem <- struct{}{}:
		p.addPendingLocked(sess)
		p.mu.Unlock()
		return true
	default:
	}
	var victim sessionCloser
	if front := p.order.Front(); front != nil {
		victim = p.order.Remove(front).(sessionCloser)
		delete(p.pending, victim)
	}
	p.mu.Unlock()
	if victim == nil {
		return false
	}
	_ = victim.Close()
	select {
	case p.sem <- struct{}{}:
	case <-time.After(evictWait):
		return false
	}
	p.mu.Lock()
	p.addPendingLocked(sess)
	p.mu.Unlock()
	return true
}

// markAuthenticated moves sess out of the pending (evictable) list. The slot
// itself is still released by release() when the session handler returns.
func (p *sessionSlots) markAuthenticated(sess sessionCloser) {
	p.mu.Lock()
	p.removePendingLocked(sess)
	p.mu.Unlock()
}

// release frees the slot held by sess. Idempotence is not required: it must be
// called exactly once per successful acquire.
func (p *sessionSlots) release(sess sessionCloser) {
	p.mu.Lock()
	p.removePendingLocked(sess)
	p.mu.Unlock()
	<-p.sem
}

func (p *sessionSlots) inUse() int { return len(p.sem) }