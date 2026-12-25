package tunnel

import (
	"net"
	"testing"
)

// chunkRecorder records the size of every Write reaching the underlying conn.
type chunkRecorder struct {
	net.Conn // embedded nil; only Write is used by boundedWriteConn in tests
	sizes    []int
	failAt   int // 1-based write index that returns an error, 0 = never
}

func (c *chunkRecorder) Write(p []byte) (int, error) {
	c.sizes = append(c.sizes, len(p))
	if c.failAt > 0 && len(c.sizes) == c.failAt {
		return len(p) / 2, net.ErrClosed
	}
	return len(p), nil
}

func TestBoundedWriteConnSplitsToMSS(t *testing.T) {
	rec := &chunkRecorder{}
	bw := newBoundedWriteConn(rec, 1200)
	const total = 5000
	buf := make([]byte, total)
	n, err := bw.Write(buf)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != total {
		t.Fatalf("Write returned %d, want %d", n, total)
	}
	sum := 0
	for i, sz := range rec.sizes {
		if sz > 1128 { // 1200 - 24 nonce - 16 tag - 8 FEC (fecHeaderSizePlus2) - 24 KCP header
			t.Fatalf("chunk %d is %d bytes, exceeds safe MSS 1128", i, sz)
		}
		sum += sz
	}
	if sum != total {
		t.Fatalf("sum of chunks = %d, want %d", sum, total)
	}
	if len(rec.sizes) != 5 { // 1128*4 + 488
		t.Fatalf("got %d chunks, want 5: %v", len(rec.sizes), rec.sizes)
	}
}

func TestBoundedWriteConnChunkMatchesKCPMSS(t *testing.T) {
	// Regression: a chunk larger than the KCP MSS causes kcp-go to split each
	// write into a full segment plus a tiny tail segment, which doubles the
	// segment count and halves the effective send window.
	rec := &chunkRecorder{}
	bw := newBoundedWriteConn(rec, 1200)
	if bw.chunk != 1128 {
		t.Fatalf("chunk = %d, want 1128 (MTU 1200 - 72 bytes kcp-go overhead)", bw.chunk)
	}
	if _, err := bw.Write(make([]byte, 1128)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(rec.sizes) != 1 || rec.sizes[0] != 1128 {
		t.Fatalf("single MSS write produced chunks %v, want [1128]", rec.sizes)
	}
}

func TestBoundedWriteConnPropagatesPartialWrite(t *testing.T) {
	rec := &chunkRecorder{failAt: 2}
	bw := newBoundedWriteConn(rec, 1200)
	n, err := bw.Write(make([]byte, 3000))
	if err == nil {
		t.Fatal("expected error from second chunk")
	}
	want := 1128 + 1128/2
	if n != want {
		t.Fatalf("returned %d bytes, want %d", n, want)
	}
}
