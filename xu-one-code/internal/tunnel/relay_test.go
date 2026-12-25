package tunnel

import (
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type relayTestConn struct {
	r      io.Reader
	w      func([]byte) (int, error)
	once   sync.Once
	closed chan struct{}
}

func (c *relayTestConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *relayTestConn) Write(p []byte) (int, error) { return c.w(p) }
func (c *relayTestConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *relayTestConn) CloseWrite() error { return nil }

// A closed smux stream fails Write with 0 bytes written; this must not be
// reported as a fatal session-level framing error.
func TestRelayClosedStreamZeroWriteNotFatal(t *testing.T) {
	aCh := make(chan struct{})
	a := &relayTestConn{r: &blockingEOFReader{ch: aCh}, w: func([]byte) (int, error) {
		return 0, io.ErrClosedPipe
	}, closed: aCh}
	b := &relayTestConn{r: strings.NewReader("x"), w: func(p []byte) (int, error) {
		return len(p), nil
	}, closed: make(chan struct{})}
	if fatal := RelayHalfCloseIdle(a, b, 100*time.Millisecond); fatal {
		t.Fatal("zero-byte closed-pipe write was treated as fatal session error")
	}
}

func TestRelayPartialWriteIsFatal(t *testing.T) {
	aCh := make(chan struct{})
	a := &relayTestConn{r: &blockingEOFReader{ch: aCh}, w: func([]byte) (int, error) {
		return 1, io.ErrClosedPipe
	}, closed: aCh}
	b := &relayTestConn{r: strings.NewReader("x"), w: func(p []byte) (int, error) {
		return len(p), nil
	}, closed: make(chan struct{})}
	if fatal := RelayHalfCloseIdle(a, b, 100*time.Millisecond); !fatal {
		t.Fatal("partial smux write must be treated as fatal")
	}
}

type blockingEOFReader struct {
	once sync.Once
	ch   <-chan struct{}
}

func (r *blockingEOFReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		if r.ch != nil {
			<-r.ch
		}
	})
	return 0, io.EOF
}
