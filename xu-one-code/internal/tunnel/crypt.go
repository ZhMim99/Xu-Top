package tunnel

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/xtaci/kcp-go/v5"
)

// Key derivation context strings. All keys are derived from the 32-byte
// pre-shared key (PSK) with HKDF-SHA256 (RFC 5869, Go 1.24 crypto/hkdf).
const (
	kdfInfoKCPClientToServer = "xu-one kcp xchacha20poly1305 v1 client-to-server"
	kdfInfoKCPServerToClient = "xu-one kcp xchacha20poly1305 v1 server-to-client"
	kdfInfoSynAuth           = "xu-one syn-hmac-sha256 v1"
)

// synWindowSeconds is the time step of the stateless SYN pre-authentication.
// The server accepts the current step and one step before/after it, so client
// and server clocks may differ by up to one full window (30s) in either
// direction (a SYN is valid for up to ~60s around its creation time).
const synWindowSeconds = 30

// GeneratePSK returns a fresh random 32-byte pre-shared key (base64 std).
func GeneratePSK() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate psk: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}

// decodePSK decodes and validates a base64 PSK (must be exactly 32 bytes).
func decodePSK(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("config: psk is empty")
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("config: psk is not valid base64: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("config: psk must decode to 32 bytes, got %d", len(raw))
	}
	return raw, nil
}

// ValidatePSK reports whether s is a well-formed base64 32-byte PSK.
func ValidatePSK(s string) error {
	_, err := decodePSK(s)
	return err
}

func deriveKey(psk []byte, info string) ([]byte, error) {
	key, err := hkdf.Key(sha256.New, psk, nil, info, 32)
	if err != nil {
		return nil, fmt.Errorf("hkdf(%q): %w", info, err)
	}
	return key, nil
}

// deriveKCPKeys derives the two directional AES-256... XChaCha20-Poly1305 keys
// from the PSK. client-to-server and server-to-client are always different
// keys, so a packet sent by one end can never be accepted by that same end
// after being reflected back (reflection attack).
func deriveKCPKeys(pskB64 string) (c2s, s2c []byte, err error) {
	psk, err := decodePSK(pskB64)
	if err != nil {
		return nil, nil, err
	}
	if c2s, err = deriveKey(psk, kdfInfoKCPClientToServer); err != nil {
		return nil, nil, err
	}
	if s2c, err = deriveKey(psk, kdfInfoKCPServerToClient); err != nil {
		return nil, nil, err
	}
	return c2s, s2c, nil
}

// directionalAEAD is a cipher.AEAD that seals with one key and opens with
// another. kcp.NewAEADCrypt wraps a single cipher.AEAD and uses it for both
// directions; handing it this adapter gives kcp-go per-direction keys while
// still using its own AEAD packet format (random 24-byte nonce || ciphertext ||
// 16-byte tag).
type directionalAEAD struct {
	seal cipher.AEAD
	open cipher.AEAD
}

func (d *directionalAEAD) NonceSize() int                    { return d.seal.NonceSize() }
func (d *directionalAEAD) Overhead() int                     { return d.seal.Overhead() }
func (d *directionalAEAD) Seal(dst, n, p, a []byte) []byte   { return d.seal.Seal(dst, n, p, a) }
func (d *directionalAEAD) Open(dst, n, c, a []byte) ([]byte, error) {
	return d.open.Open(dst, n, c, a)
}

// newKCPBlock builds the kcp-go BlockCrypt for one end: XChaCha20-Poly1305 via
// kcp.NewAEADCrypt, sealing with the outgoing direction key and opening with
// the incoming direction key.
func newKCPBlock(pskB64 string, isClient bool) (kcp.BlockCrypt, error) {
	c2s, s2c, err := deriveKCPKeys(pskB64)
	if err != nil {
		return nil, err
	}
	sealKey, openKey := s2c, c2s
	if isClient {
		sealKey, openKey = c2s, s2c
	}
	seal, err := chacha20poly1305.NewX(sealKey)
	if err != nil {
		return nil, fmt.Errorf("kcp seal key: %w", err)
	}
	open, err := chacha20poly1305.NewX(openKey)
	if err != nil {
		return nil, fmt.Errorf("kcp open key: %w", err)
	}
	return kcp.NewAEADCrypt(&directionalAEAD{seal: seal, open: open}), nil
}

// newPayloadVerifier returns a faketcp payload verifier that accepts a payload
// only if it is an authentic kcp-go AEAD packet in the given inbound
// direction (fromClient true on the server, false on the client). It is used
// to decide whether a half-open FakeTCP peer may become established.
func newPayloadVerifier(pskB64 string, fromClient bool) (func(payload []byte) bool, error) {
	c2s, s2c, err := deriveKCPKeys(pskB64)
	if err != nil {
		return nil, err
	}
	key := s2c
	if fromClient {
		key = c2s
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("payload verifier: %w", err)
	}
	ns := aead.NonceSize()
	overhead := aead.Overhead()
	return func(payload []byte) bool {
		if len(payload) < ns+overhead {
			return false
		}
		_, err := aead.Open(nil, payload[:ns], payload[ns:], nil)
		return err == nil
	}, nil
}

// synAuth implements faketcp.SynAuth: the 32-bit SYN sequence number is
// truncated HMAC-SHA256(synKey, window || nonce) in the low 16 bits plus a
// 16-bit random nonce in the high 16 bits. The server verifies it without
// keeping any state: failures allocate nothing and send nothing.
//
// Numbers:
//   - Blind forgery: 2^-16 per attempt (one 16-bit tag). An attacker sending
//     100k forged SYNs gets ~1.5 accepted on average, each creating only a
//     half-open peer that is evicted first and expires after 6s; it can never
//     become established without a valid AEAD payload.
//   - Clock skew tolerance: window 30s, server accepts w-1, w, w+1, so clocks
//     may differ by up to 30s either way; a token is accepted for at most ~90s.
//   - Replay by an on-path observer: a captured SYN can be replayed to the
//     server within that window. It only yields a SYN|ACK to the (possibly
//     spoofed) source and a half-open peer entry; no session or data can be
//     established without the PSK.
type synAuth struct {
	key []byte
}

func newSynAuth(pskB64 string) (*synAuth, error) {
	psk, err := decodePSK(pskB64)
	if err != nil {
		return nil, err
	}
	key, err := deriveKey(psk, kdfInfoSynAuth)
	if err != nil {
		return nil, err
	}
	return &synAuth{key: key}, nil
}

func (a *synAuth) tag(window uint32, nonce uint16) uint16 {
	mac := hmac.New(sha256.New, a.key)
	var buf [4 + 2]byte
	binary.BigEndian.PutUint32(buf[:4], window)
	binary.BigEndian.PutUint16(buf[4:], nonce)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	return binary.BigEndian.Uint16(sum[:2])
}

// MakeISN returns a SYN ISN valid around now.
func (a *synAuth) MakeISN(now time.Time) uint32 {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("tunnel: crypto/rand failed: " + err.Error())
	}
	nonce := binary.BigEndian.Uint16(b[:])
	window := uint32(now.Unix() / synWindowSeconds)
	tag := a.tag(window, nonce)
	return uint32(nonce)<<16 | uint32(tag)
}

// VerifyISN reports whether isn carries a valid tag for the current, previous
// or next time window.
func (a *synAuth) VerifyISN(isn uint32, now time.Time) bool {
	nonce := uint16(isn >> 16)
	tag := uint16(isn)
	w := now.Unix() / synWindowSeconds
	for d := int64(-1); d <= 1; d++ {
		cand := w + d
		if cand < 0 {
			continue
		}
		if a.tag(uint32(cand), nonce) == tag {
			return true
		}
	}
	return false
}