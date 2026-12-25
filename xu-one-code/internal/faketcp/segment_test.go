package faketcp

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestIPv4HeaderChecksumKnownVector(t *testing.T) {
	// Classic worked example (IPv4 header from a UDP packet, checksum 0xb861):
	// 4500 0073 0000 4000 4011 0000 c0a8 0001 c0a8 00c7
	hdr := []byte{
		0x45, 0x00, 0x00, 0x73, 0x00, 0x00, 0x40, 0x00, 0x40, 0x11, 0x00, 0x00,
		0xc0, 0xa8, 0x00, 0x01, 0xc0, 0xa8, 0x00, 0xc7,
	}
	if got := ipv4HeaderChecksum(hdr); got != 0xb861 {
		t.Fatalf("ipv4HeaderChecksum = %#04x, want 0xb861", got)
	}
	// Putting the checksum into the header must make the header verify to zero.
	binary.BigEndian.PutUint16(hdr[10:12], 0xb861)
	if got := ipv4HeaderChecksum(hdr); got != 0 {
		t.Fatalf("verification of header with checksum = %#04x, want 0", got)
	}
}

func TestTCPChecksumVerifies(t *testing.T) {
	src := [4]byte{192, 168, 1, 10}
	dst := [4]byte{203, 0, 113, 7}
	for _, flags := range []byte{flagSYN, flagSYN | flagACK, flagACK, flagPSH | flagACK} {
		for _, plen := range []int{0, 1, 2, 13, 1200, MaxPayload} {
			payload := make([]byte, plen)
			for i := range payload {
				payload[i] = byte(i*7 + 3)
			}
			buf := make([]byte, maxSegmentSize)
			seg := buildSegment(buf, 40000, 4000, 0xdeadbeef, 0x01020304, flags, defaultWindow, payload)
			if got, want := len(seg), segmentSize(flags, plen); got != want {
				t.Fatalf("flags %#x plen %d: segment length %d, want %d", flags, plen, got, want)
			}
			cs := tcpChecksum(src, dst, seg)
			binary.BigEndian.PutUint16(seg[16:18], cs)
			// With the checksum in place, the one's-complement sum of the
			// pseudo header plus segment must be all ones, i.e. fold16 == 0.
			sum := uint32(len(seg)) + 6
			sum = sum16(sum, src[:])
			sum = sum16(sum, dst[:])
			sum = sum16(sum, seg)
			if fold16(sum) != 0 {
				t.Fatalf("flags %#x plen %d: checksum %#04x does not verify", flags, plen, cs)
			}
			if cs == 0 {
				t.Fatalf("flags %#x plen %d: checksum must not be zero", flags, plen)
			}
		}
	}
}

func TestTCPSegmentRoundTrip(t *testing.T) {
	src := [4]byte{10, 0, 0, 1}
	dst := [4]byte{10, 0, 0, 2}
	payload := []byte("hello fake tcp")
	buf := make([]byte, maxSegmentSize)

	for _, flags := range []byte{flagSYN, flagSYN | flagACK, flagPSH | flagACK} {
		seg := buildSegment(buf, 51234, 4000, 0x11223344, 0x55667788, flags, 65535, payload[:0])
		if flags&flagPSH != 0 {
			seg = buildSegment(buf, 51234, 4000, 0x11223344, 0x55667788, flags, 65535, payload)
		}
		binary.BigEndian.PutUint16(seg[16:18], tcpChecksum(src, dst, seg))
		h, err := parseSegment(seg)
		if err != nil {
			t.Fatalf("flags %#x: parseSegment: %v", flags, err)
		}
		if h.srcPort != 51234 || h.dstPort != 4000 {
			t.Fatalf("flags %#x: ports %d->%d", flags, h.srcPort, h.dstPort)
		}
		if h.seq != 0x11223344 || h.ack != 0x55667788 {
			t.Fatalf("flags %#x: seq/ack %#x/%#x", flags, h.seq, h.ack)
		}
		if h.flags != flags || h.window != 65535 {
			t.Fatalf("flags %#x: parsed flags %#x window %d", flags, h.flags, h.window)
		}
		if flags&flagSYN != 0 {
			if h.off != 28 {
				t.Fatalf("SYN header length = %d, want 28 (MSS + SACK permitted options)", h.off)
			}
			opts := seg[20:28]
			want := []byte{2, 4, 0x05, 0xb4, 4, 2, 1, 1}
			if !bytes.Equal(opts, want) {
				t.Fatalf("SYN options = % x, want % x", opts, want)
			}
			if len(seg[h.off:]) != 0 {
				t.Fatalf("SYN carries %d payload bytes", len(seg[h.off:]))
			}
		} else {
			if h.off != 20 {
				t.Fatalf("data header length = %d, want 20", h.off)
			}
			if !bytes.Equal(seg[h.off:], payload) {
				t.Fatalf("payload = %q, want %q", seg[h.off:], payload)
			}
		}
	}
}

func TestParseSegmentRejectsBadInput(t *testing.T) {
	if _, err := parseSegment(make([]byte, 19)); err == nil {
		t.Fatal("19-byte buffer accepted")
	}
	b := make([]byte, 20)
	b[12] = 4 << 4 // data offset 4 -> 16 bytes < 20
	if _, err := parseSegment(b); err == nil {
		t.Fatal("data offset 4 accepted")
	}
	b[12] = 15 << 4 // data offset 15 -> 60 bytes > len
	if _, err := parseSegment(b); err == nil {
		t.Fatal("data offset beyond buffer accepted")
	}
}

func TestSeqAfter(t *testing.T) {
	cases := []struct {
		a, b uint32
		want bool
	}{
		{2, 1, true},
		{1, 2, false},
		{0, 0xffffffff, true}, // wrap-around
		{0xffffffff, 0, false},
	}
	for _, c := range cases {
		if got := seqAfter(c.a, c.b); got != c.want {
			t.Errorf("seqAfter(%#x, %#x) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
