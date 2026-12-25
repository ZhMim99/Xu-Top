package faketcp

import (
	"encoding/binary"
	"errors"
)

// TCP flag bits.
const (
	flagFIN byte = 0x01
	flagSYN byte = 0x02
	flagRST byte = 0x04
	flagPSH byte = 0x08
	flagACK byte = 0x10
)

const (
	tcpHeaderLen = 20
	tcpOptLenSYN = 8 // MSS(4) + SACK permitted(2) + NOP(1) + NOP(1)

	// MaxPayload is the largest payload WriteTo accepts. With the 20-byte IPv4
	// header and a 20-byte TCP header this keeps the IP packet at most 1480
	// bytes (below the 1500-byte Ethernet MTU) and leaves headroom above
	// kcp-go's MTU of 1200.
	MaxPayload = 1440

	maxSegmentSize = tcpHeaderLen + tcpOptLenSYN + MaxPayload
)

var errShortSegment = errors.New("faketcp: short tcp segment")

// segmentHeader is the parsed, fixed part of a TCP header.
type segmentHeader struct {
	srcPort uint16
	dstPort uint16
	seq     uint32
	ack     uint32
	flags   byte
	window  uint16
	off     int // header length in bytes, including options
}

// parseSegment parses the fixed TCP header from b, which starts at the TCP header.
func parseSegment(b []byte) (segmentHeader, error) {
	var h segmentHeader
	if len(b) < tcpHeaderLen {
		return h, errShortSegment
	}
	h.srcPort = binary.BigEndian.Uint16(b[0:2])
	h.dstPort = binary.BigEndian.Uint16(b[2:4])
	h.seq = binary.BigEndian.Uint32(b[4:8])
	h.ack = binary.BigEndian.Uint32(b[8:12])
	h.flags = b[13]
	h.window = binary.BigEndian.Uint16(b[14:16])
	h.off = int(b[12]>>4) * 4
	if h.off < tcpHeaderLen || h.off > len(b) {
		return h, errShortSegment
	}
	return h, nil
}

// optionsLen returns the number of option bytes buildSegment appends for flags.
func optionsLen(flags byte) int {
	if flags&flagSYN != 0 {
		return tcpOptLenSYN
	}
	return 0
}

// segmentSize returns TCP header + options + payload length.
func segmentSize(flags byte, payloadLen int) int {
	return tcpHeaderLen + optionsLen(flags) + payloadLen
}

// buildSegment writes a TCP header (with MSS + SACK-permitted options on SYN
// segments) followed by payload into dst and returns the written slice.
// The checksum field is left zero; the caller fills it with tcpChecksum or
// tcpChecksum6.
func buildSegment(dst []byte, srcPort, dstPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte) []byte {
	optLen := optionsLen(flags)
	n := tcpHeaderLen + optLen + len(payload)
	seg := dst[:n]
	binary.BigEndian.PutUint16(seg[0:2], srcPort)
	binary.BigEndian.PutUint16(seg[2:4], dstPort)
	binary.BigEndian.PutUint32(seg[4:8], seq)
	binary.BigEndian.PutUint32(seg[8:12], ack)
	seg[12] = byte((tcpHeaderLen+optLen)/4) << 4
	seg[13] = flags
	binary.BigEndian.PutUint16(seg[14:16], window)
	seg[16], seg[17] = 0, 0
	seg[18], seg[19] = 0, 0
	if optLen > 0 {
		o := seg[tcpHeaderLen:]
		// MSS = 1460
		o[0], o[1], o[2], o[3] = 2, 4, 0x05, 0xb4
		// SACK permitted
		o[4], o[5] = 4, 2
		// NOP, NOP: pad to a 4-byte boundary
		o[6], o[7] = 1, 1
	}
	copy(seg[tcpHeaderLen+optLen:], payload)
	return seg
}

// sum16 adds b (zero-padded to an even length) to sum in one's-complement arithmetic.
func sum16(sum uint32, b []byte) uint32 {
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

// fold16 folds sum to 16 bits and complements it.
func fold16(sum uint32) uint16 {
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// tcpChecksum computes the RFC 793 TCP checksum over the IPv4 pseudo header
// (src, dst, zero, protocol=6, TCP length) and the TCP segment.
func tcpChecksum(src, dst [4]byte, seg []byte) uint16 {
	sum := uint32(len(seg)) + 6 // pseudo header: protocol (6) + TCP length
	sum = sum16(sum, src[:])
	sum = sum16(sum, dst[:])
	sum = sum16(sum, seg)
	return fold16(sum)
}

// tcpChecksum6 computes the RFC 8200 TCP checksum over the IPv6 pseudo header
// (src, dst, upper-layer length, zeros, next header = 6) and the TCP segment.
func tcpChecksum6(src, dst [16]byte, seg []byte) uint16 {
	var tail [8]byte
	binary.BigEndian.PutUint32(tail[0:4], uint32(len(seg)))
	tail[7] = 6 // next header: TCP
	sum := sum16(0, src[:])
	sum = sum16(sum, dst[:])
	sum = sum16(sum, tail[:])
	sum = sum16(sum, seg)
	return fold16(sum)
}

// ipv4HeaderChecksum computes the checksum of a 20-byte IPv4 header whose
// checksum field is zero.
func ipv4HeaderChecksum(hdr []byte) uint16 {
	return fold16(sum16(0, hdr))
}