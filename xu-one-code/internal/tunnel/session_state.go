package tunnel

import "sync"

// serverSessionState holds per-KCP-session server state that is not related
// to send-window allocation. cancels maps a server-side smux stream ID to a
// function that closes its target connection and stream when the client
// cancels the request (client sends the stream ID over the session's control
// stream).
type serverSessionState struct {
	mu      sync.Mutex
	cancels map[uint32]func()
}

func newServerSessionState() *serverSessionState {
	return &serverSessionState{cancels: make(map[uint32]func())}
}

func (ss *serverSessionState) addCancel(id uint32, fn func()) {
	if ss == nil {
		return
	}
	ss.mu.Lock()
	if ss.cancels == nil {
		ss.cancels = make(map[uint32]func())
	}
	ss.cancels[id] = fn
	ss.mu.Unlock()
}

func (ss *serverSessionState) removeCancel(id uint32) {
	if ss == nil {
		return
	}
	ss.mu.Lock()
	delete(ss.cancels, id)
	ss.mu.Unlock()
}

func (ss *serverSessionState) cancel(id uint32) {
	if ss == nil {
		return
	}
	ss.mu.Lock()
	fn := ss.cancels[id]
	delete(ss.cancels, id)
	ss.mu.Unlock()
	if fn != nil {
		fn()
	}
}
