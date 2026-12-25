package tunnel

import (
	"io"
	"math"
	"net"

	"github.com/ZhMim99/Xu-One/internal/faketcp"
)

// boundedWriteConn splits writes into at most one KCP MSS-sized chunk before
// passing them to the underlying kcp.UDPSession.
//
// kcp-go v5.6.70 does not export WaitSnd or a per-session queue-limit knob on
// UDPSession. In its WriteBuffers implementation it checks WaitSnd() <
// snd_wnd only once before accepting the whole input slice. A TLS record can
// be up to 16 KiB (~14 segments at MTU 1200), so one Write could overshoot
// the configured kcp_send_window by an entire record. Splitting here makes
// each admitted write at most one segment, so the internal check blocks at
// WaitSnd == snd_wnd and each session's local pending queue
// (snd_queue + snd_buf, i.e. KCP WaitSnd) is bounded exactly by the
// configured kcp_send_window.
//
// The chunk size reserves the exact worst-case kcp-go v5.6.70 per-packet
// overhead: XChaCha20-Poly1305 nonce (24) + tag (16) + FEC header with 2-byte
// length field fecHeaderSizePlus2 (8) + KCP header (24) = 72 bytes. Note that
// reserving only 6 bytes for the FEC header makes the chunk 2 bytes larger
// than the actual KCP MSS; kcp-go then splits every full write into a full
// segment plus a 2-byte segment, halving the useful send window and inflating
// FEC/retransmission overhead. Keep this in sync with kcp-go's header sizing.
type boundedWriteConn struct {
	net.Conn
	chunk      int
	pacer      *faketcp.RateLimiter
	wireFactor func() float64
}

// newBoundedWriteConnPaced returns a boundedWriteConn that additionally paces
// writes before they enter KCP. Pacing after KCP flush (FakeTCP's SendLimiter)
// starts the KCP RTO clock while packets are still queued, so a large window
// under a rate cap causes spurious retransmissions. Smoothing before Write
// keeps the KCP flight small and lets the FakeTCP limiter remain the exact
// wire-rate safety cap.
func newBoundedWriteConnPaced(conn net.Conn, mtu int, pacer *faketcp.RateLimiter, wireFactor func() float64) *boundedWriteConn {
	bw := newBoundedWriteConn(conn, mtu)
	bw.pacer = pacer
	bw.wireFactor = wireFactor
	return bw
}

func newBoundedWriteConn(conn net.Conn, mtu int) *boundedWriteConn {
	const kcpGoV56Overhead = 24 + 16 + 8 + 24
	chunk := mtu - kcpGoV56Overhead
	if chunk < 64 {
		chunk = 64
	}
	return &boundedWriteConn{Conn: conn, chunk: chunk}
}

func (c *boundedWriteConn) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n := len(b)
		if n > c.chunk {
			n = c.chunk
		}
		if c.pacer != nil {
			// KCP header (24) + FEC header (8) + AEAD nonce/tag (40) + IPv6/IP
			// + TCP header (60). FEC parity expansion is included via
			// wireFactor so the pre-shaper tracks the current parity limit.
			wire := float64(n + 72 + 60)
			if c.wireFactor != nil {
				wire *= c.wireFactor()
			}
			c.pacer.Wait(int(math.Ceil(wire)))
		}
		wn, err := c.Conn.Write(b[:n])
		total += wn
		if err != nil {
			return total, err
		}
		if wn != n {
			return total, io.ErrShortWrite
		}
		b = b[n:]
	}
	return total, nil
}
