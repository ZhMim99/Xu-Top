package tunnel

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"
)

// sealPacket builds a kcp-go AEAD packet (nonce || ciphertext || tag) the same
// way kcp-go does on the wire, using the block's outgoing key.
func sealPacket(t *testing.T, bc interface{}, plaintext []byte) []byte {
	t.Helper()
	aead, ok := bc.(cipher.AEAD)
	if !ok {
		t.Fatalf("block %T does not implement cipher.AEAD", bc)
	}
	ns := aead.NonceSize()
	// kcp-go's aeadCrypt.Seal requires spare capacity for plaintext+overhead.
	out := make([]byte, ns, ns+len(plaintext)+aead.Overhead())
	if _, err := rand.Read(out); err != nil {
		t.Fatal(err)
	}
	nonce := append([]byte(nil), out...)
	return aead.Seal(out, nonce, plaintext, nil)
}

func openPacket(aead cipher.AEAD, payload []byte) ([]byte, error) {
	ns := aead.NonceSize()
	return aead.Open(nil, payload[:ns], payload[ns:], nil)
}

// TestKCPBlockDirectionalAEAD checks:
//   - client -> server decrypts with the server block and vice versa
//   - a packet reflected back to its sender is rejected (direction keys differ)
//   - a wrong PSK is rejected
//   - tampering is rejected
func TestKCPBlockDirectionalAEAD(t *testing.T) {
	cBlock, err := newKCPBlock(testPSK, true)
	if err != nil {
		t.Fatal(err)
	}
	sBlock, err := newKCPBlock(testPSK, false)
	if err != nil {
		t.Fatal(err)
	}
	otherPSK, err := GeneratePSK()
	if err != nil {
		t.Fatal(err)
	}
	wrongBlock, err := newKCPBlock(otherPSK, true)
	if err != nil {
		t.Fatal(err)
	}
	cAEAD := cBlock.(cipher.AEAD)
	sAEAD := sBlock.(cipher.AEAD)
	wAEAD := wrongBlock.(cipher.AEAD)

	if cAEAD.NonceSize() != 24 || cAEAD.Overhead() != 16 {
		t.Fatalf("nonce=%d overhead=%d, want 24/16 (XChaCha20-Poly1305)", cAEAD.NonceSize(), cAEAD.Overhead())
	}

	msg := []byte("kcp segment payload")
	c2s := sealPacket(t, cBlock, msg)
	if got, err := openPacket(sAEAD, c2s); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("server cannot open client packet: %v", err)
	}
	// Reflection: the packet the client sent must not open with the client's own keys.
	if _, err := openPacket(cAEAD, c2s); err == nil {
		t.Fatal("client opened its own outgoing packet (reflection not prevented)")
	}
	// Wrong key.
	if _, err := openPacket(wAEAD, c2s); err == nil {
		t.Fatal("packet opened with a wrong PSK")
	}
	// Tampering.
	bad := append([]byte(nil), c2s...)
	bad[len(bad)-1] ^= 1
	if _, err := openPacket(sAEAD, bad); err == nil {
		t.Fatal("tampered packet accepted")
	}

	// Server -> client works, and does not open on the server itself.
	s2c := sealPacket(t, sBlock, msg)
	if got, err := openPacket(cAEAD, s2c); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("client cannot open server packet: %v", err)
	}
	if _, err := openPacket(sAEAD, s2c); err == nil {
		t.Fatal("server opened its own outgoing packet (reflection not prevented)")
	}
}

// TestPayloadVerifier checks the faketcp half-open -> established gate: only
// an authentic inbound payload passes.
func TestPayloadVerifier(t *testing.T) {
	cBlock, err := newKCPBlock(testPSK, true)
	if err != nil {
		t.Fatal(err)
	}
	sBlock, err := newKCPBlock(testPSK, false)
	if err != nil {
		t.Fatal(err)
	}
	otherPSK, _ := GeneratePSK()
	otherBlock, _ := newKCPBlock(otherPSK, true)

	serverVerify, err := newPayloadVerifier(testPSK, true) // accepts client->server
	if err != nil {
		t.Fatal(err)
	}
	clientVerify, err := newPayloadVerifier(testPSK, false) // accepts server->client
	if err != nil {
		t.Fatal(err)
	}

	c2s := sealPacket(t, cBlock, []byte("hello from client"))
	if !serverVerify(c2s) {
		t.Fatal("server verifier rejected authentic client payload")
	}
	if clientVerify(c2s) {
		t.Fatal("client verifier accepted client->server payload (direction mix-up)")
	}
	if serverVerify(sealPacket(t, otherBlock, []byte("wrong key"))) {
		t.Fatal("verifier accepted payload from a wrong PSK")
	}
	if serverVerify(c2s[:20]) || serverVerify(nil) || serverVerify([]byte("garbage")) {
		t.Fatal("verifier accepted short/garbage payload")
	}
	tampered := append([]byte(nil), c2s...)
	tampered[len(tampered)-1] ^= 0x80
	if serverVerify(tampered) {
		t.Fatal("verifier accepted tampered payload")
	}
	s2c := sealPacket(t, sBlock, []byte("hello from server"))
	if !clientVerify(s2c) || serverVerify(s2c) {
		t.Fatal("s2c payload direction check failed")
	}
}

// TestSynAuth checks stateless SYN pre-authentication.
func TestSynAuth(t *testing.T) {
	a, err := newSynAuth(testPSK)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	isn := a.MakeISN(now)
	if !a.VerifyISN(isn, now) {
		t.Fatal("valid ISN rejected")
	}
	// Clock skew: window is 30s and w-1/w/w+1 are accepted.
	if !a.VerifyISN(isn, now.Add(-30*time.Second)) && !a.VerifyISN(isn, now.Add(-time.Second)) {
		t.Fatal("ISN rejected within skew tolerance")
	}
	// A second valid ISN exists for the adjacent window; verify one token is
	// good for the current and the neighbouring windows only.
	w := now.Unix() / synWindowSeconds
	nonce := uint16(isn >> 16)
	if isn != uint32(nonce)<<16|uint32(a.tag(uint32(w), nonce)) {
		t.Fatal("ISN layout mismatch")
	}
	if !a.VerifyISN(isn, now.Add(time.Duration(synWindowSeconds)*time.Second)) &&
		!a.VerifyISN(isn, now.Add(time.Duration(synWindowSeconds+1)*time.Second)) {
		t.Fatal("ISN rejected in adjacent window")
	}
	if a.VerifyISN(isn, now.Add(3*synWindowSeconds*time.Second)) {
		t.Fatal("ISN accepted far outside the time window")
	}
	// Flip one bit of the tag -> must fail.
	if a.VerifyISN(isn^1, now) {
		t.Fatal("ISN with modified tag accepted")
	}
	// Flip one bit of the nonce -> must fail (tag binds the nonce).
	if a.VerifyISN(isn^(1<<16), now) {
		t.Fatal("ISN with modified nonce accepted")
	}

	otherPSK, _ := GeneratePSK()
	b, _ := newSynAuth(otherPSK)
	if b.VerifyISN(isn, now) {
		t.Fatal("ISN accepted under a different PSK")
	}

	if err := ValidatePSK(base64.StdEncoding.EncodeToString(make([]byte, 16))); err == nil {
		t.Fatal("16-byte key accepted as PSK")
	}
}