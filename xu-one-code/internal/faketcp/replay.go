package faketcp

import "crypto/sha256"

// replayWindowSize is how many recent payload digests the replay cache keeps.
const replayWindowSize = 8192

// replayCache is a bounded, best-effort duplicate detector for inbound
// payloads, keyed by the first 16 bytes of SHA-256(payload).
//
// It is a mitigation, NOT a security boundary:
//   - It only remembers the last replayWindowSize payloads; an older ciphertext
//     replayed after its entry was evicted is not detected here (KCP's own
//     sequence-number dedup and the TLS 1.3 record layer still reject or
//     ignore it).
//   - The cache is in memory only and is lost on restart.
//   - It assumes payloads from legitimate senders are unique ciphertexts. With
//     kcp-go AEAD every packet (including retransmissions and FEC parity) is
//     sealed with a fresh random nonce, so identical payload bytes never occur
//     legitimately. Only enable it together with AEAD.
//
// It must only be used from a single goroutine (PacketConn.readLoop, or tests
// calling handleSegment sequentially).
type replayCache struct {
	ring [][16]byte
	used int
	next int
	seen map[[16]byte]struct{}
}

func newReplayCache(size int) *replayCache {
	if size <= 0 {
		size = replayWindowSize
	}
	return &replayCache{
		ring: make([][16]byte, size),
		seen: make(map[[16]byte]struct{}, size),
	}
}

// observed records p and reports whether the same digest is already in the
// recent window. Duplicates are not recorded again.
func (r *replayCache) observed(p []byte) bool {
	sum := sha256.Sum256(p)
	var k [16]byte
	copy(k[:], sum[:16])
	if _, ok := r.seen[k]; ok {
		return true
	}
	if r.used == len(r.ring) {
		delete(r.seen, r.ring[r.next])
	} else {
		r.used++
	}
	r.ring[r.next] = k
	r.next = (r.next + 1) % len(r.ring)
	r.seen[k] = struct{}{}
	return false
}