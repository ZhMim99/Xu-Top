package tunnel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync/atomic"
	"time"
)

// Address types used in the client->server request header. The numbering is
// the SOCKS5 one (RFC 1928) so the client can forward the ATYP byte unchanged.
const (
	AtypIPv4   = 1
	AtypDomain = 3
	AtypIPv6   = 4
)

// Server reply codes written on each stream after the request header.
const (
	ReplyOK      byte = 0
	ReplyFailure byte = 1
)

// WriteRequest writes the target address of a stream request:
//
//	[atyp:1][addr (4 bytes | 16 bytes | 1-byte length + domain)][port:2 big-endian]
func WriteRequest(w io.Writer, atyp byte, addr []byte, port uint16) error {
	buf := make([]byte, 0, 2+len(addr)+2)
	buf = append(buf, atyp)
	switch atyp {
	case AtypIPv4:
		if len(addr) != 4 {
			return fmt.Errorf("invalid IPv4 length %d", len(addr))
		}
	case AtypIPv6:
		if len(addr) != 16 {
			return fmt.Errorf("invalid IPv6 length %d", len(addr))
		}
	case AtypDomain:
		if len(addr) == 0 || len(addr) > 255 {
			return fmt.Errorf("invalid domain length %d", len(addr))
		}
		buf = append(buf, byte(len(addr)))
	default:
		return fmt.Errorf("unsupported address type %d", atyp)
	}
	buf = append(buf, addr...)
	buf = binary.BigEndian.AppendUint16(buf, port)
	_, err := w.Write(buf)
	return err
}

// ReadRequest reads a request header written by WriteRequest.
func ReadRequest(r io.Reader) (atyp byte, addr []byte, port uint16, err error) {
	var one [1]byte
	if _, err = io.ReadFull(r, one[:]); err != nil {
		return 0, nil, 0, err
	}
	addr, port, err = readRequestAfterATYP(r, one[0])
	return one[0], addr, port, err
}

// readRequestAfterATYP reads the rest of a request header after the caller
// has already consumed the ATYP byte (used by the server to distinguish
// control streams, ATYP 0, from proxy requests).
func readRequestAfterATYP(r io.Reader, atyp byte) (addr []byte, port uint16, err error) {
	var one [1]byte
	switch atyp {
	case AtypIPv4:
		addr = make([]byte, 4)
		_, err = io.ReadFull(r, addr)
	case AtypIPv6:
		addr = make([]byte, 16)
		_, err = io.ReadFull(r, addr)
	case AtypDomain:
		if _, err = io.ReadFull(r, one[:]); err != nil {
			return nil, 0, err
		}
		if one[0] == 0 {
			return nil, 0, errors.New("empty domain name")
		}
		addr = make([]byte, int(one[0]))
		_, err = io.ReadFull(r, addr)
	default:
		return nil, 0, fmt.Errorf("unsupported address type %d", atyp)
	}
	if err != nil {
		return nil, 0, err
	}
	var pb [2]byte
	if _, err = io.ReadFull(r, pb[:]); err != nil {
		return nil, 0, err
	}
	return addr, binary.BigEndian.Uint16(pb[:]), nil
}

// HostPort formats a request address as "host:port" for net.Dial.
func HostPort(atyp byte, addr []byte, port uint16) string {
	ps := strconv.Itoa(int(port))
	if atyp == AtypDomain {
		return net.JoinHostPort(string(addr), ps)
	}
	return net.JoinHostPort(net.IP(addr).String(), ps)
}

func isBenignClosedStreamError(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

type closeWriter interface {
	CloseWrite() error
}

// Relay copies data in both directions between a and b until both directions
// have finished. When one direction ends, it half-closes the destination
// (CloseWrite) instead of closing it, so the other direction keeps flowing
// until it finishes too. Callers are responsible for closing a and b
// afterwards.
func Relay(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	cp := func(dst, src io.ReadWriteCloser) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// RelayHalfCloseIdle behaves like Relay (half-closing the destination when one
// direction ends), but once the first direction has finished, if the remaining
// direction moves no bytes for idle, both sides are closed to unblock it.
// This prevents a cancelled download (client closes its smux stream while the
// target keeps sending) from leaving a server-side target connection and
// goroutines stuck on a blocked stream.Write forever. Normal half-close
// request/response flows that finish within idle are unaffected.
//
// The boolean result reports a failed or short write into a (the caller passes
// the smux stream as a). Such an error can leave a smux frame half-written on
// the wire, which desynchronizes the whole smux session; callers must close the
// session instead of trying to reuse it.
func RelayHalfCloseIdle(a, b io.ReadWriteCloser, idle time.Duration) (fatalA bool) {
	done := make(chan struct{}, 2)
	var lastActivity atomic.Int64
	var fatal atomic.Bool
	lastActivity.Store(time.Now().UnixNano())
	cp := func(dst, src io.ReadWriteCloser) {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				lastActivity.Store(time.Now().UnixNano())
				wn, werr := dst.Write(buf[:n])
				if werr == nil && wn != n {
					werr = io.ErrShortWrite
				}
				if werr != nil {
					if dst == a {
						// Closing the stream normally (client cancelled or finished)
						// produces io.ErrClosedPipe with 0 bytes written. Nothing was
						// put on the wire, so the smux session framing is intact and
						// sibling streams on the same session must keep running.
						// Only a partial write (or an unexpected stream failure after
						// some bytes were accepted) can desynchronize the session.
						if wn > 0 || !isBenignClosedStreamError(werr) {
							fatal.Store(true)
							log.Printf("relay: write to smux stream failed (%d/%d bytes): %v; closing session to avoid partial frame", wn, n, werr)
						}
						_ = a.Close()
						_ = b.Close()
					}
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		if !fatal.Load() {
			if cw, ok := dst.(closeWriter); ok {
				_ = cw.CloseWrite()
			} else {
				_ = dst.Close()
			}
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done // first direction ended; the other may still be half-open

	timer := time.NewTimer(idle)
	defer timer.Stop()
	last := lastActivity.Load()
	for {
		select {
		case <-done:
			return fatal.Load()
		case <-timer.C:
			now := lastActivity.Load()
			if now != last {
				last = now
				timer.Reset(idle)
				continue
			}
			// No bytes moved for idle after the first half closed: give up and
			// close both sides to unblock the remaining copy goroutine.
			_ = a.Close()
			_ = b.Close()
			<-done
			return fatal.Load()
		}
	}
}
