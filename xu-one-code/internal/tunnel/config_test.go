package tunnel

import "testing"

// testPSK is a fixed 32-byte base64 key used by the tests.
const testPSK = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

func TestFECNormalizeDefaults(t *testing.T) {
	c := ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK}
	if err := c.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if c.FECData != DefaultFECData || c.FECParity != DefaultFECParity {
		t.Fatalf("fec = %d/%d, want %d/%d", c.FECData, c.FECParity, DefaultFECData, DefaultFECParity)
	}
	if c.KCPWindow != DefaultKCPWindow || c.KCPSendWindow != DefaultKCPSendWindow || c.KCPRecvWindow != DefaultKCPRecvWindow {
		t.Fatalf("windows = %d/%d/%d, want %d/%d/%d", c.KCPWindow, c.KCPSendWindow, c.KCPRecvWindow,
			DefaultKCPWindow, DefaultKCPSendWindow, DefaultKCPRecvWindow)
	}
	if c.TxRateKBps != 0 {
		t.Fatalf("tx_rate = %d, want 0", c.TxRateKBps)
	}
}

func TestFECDisableExplicit(t *testing.T) {
	s := ServerConfig{Listen: "127.0.0.1", CertFile: "c", KeyFile: "k", ClientPin: "p", FECData: 10, FECParity: 0, PSK: testPSK}
	if err := s.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if s.FECParity != 0 {
		t.Fatalf("parity = %d, want 0 (FEC disabled)", s.FECParity)
	}
}

func TestFECValidateErrors(t *testing.T) {
	cases := []struct {
		data, parity int
		ok           bool
	}{
		{0, 0, true},     // defaults
		{10, 0, true},    // disabled
		{0, 3, false},    // parity without data
		{-1, 0, false},   // negative data
		{200, 57, false}, // sum > 256
		{200, 56, true},  // sum == 256
		{10, -1, false},
	}
	for _, tc := range cases {
		_, _, err := normalizeFEC(tc.data, tc.parity)
		if (err == nil) != tc.ok {
			t.Fatalf("normalizeFEC(%d,%d): err=%v, want ok=%v", tc.data, tc.parity, err, tc.ok)
		}
	}
}

func TestKCPWindowAndRateValidate(t *testing.T) {
	c := ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK, KCPWindow: 4}
	if err := c.Normalize(); err == nil {
		t.Fatal("expected error for kcp_window < 16")
	}
	c = ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK, TxRateKBps: -1}
	if err := c.Normalize(); err == nil {
		t.Fatal("expected error for negative tx_rate_kbps")
	}
	c = ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK, FECData: 8, FECParity: 2, KCPWindow: 8192, TxRateKBps: 20000}
	if err := c.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	bundle, err := c.EncodeBundle()
	if err != nil {
		t.Fatalf("EncodeBundle: %v", err)
	}
	got, err := DecodeBundle(bundle)
	if err != nil {
		t.Fatalf("DecodeBundle: %v", err)
	}
	if got.FECData != 8 || got.FECParity != 2 || got.KCPWindow != 8192 || got.TxRateKBps != 20000 || got.PSK != testPSK {
		t.Fatalf("roundtrip lost new fields: %+v", got)
	}
	// Legacy kcp_window without split fields still drives both directions when
	// it is not the default value.
	if got.KCPSendWindow != 8192 || got.KCPRecvWindow != 8192 {
		t.Fatalf("legacy fallback windows = send %d recv %d, want 8192/8192", got.KCPSendWindow, got.KCPRecvWindow)
	}
}

func TestKCPSplitWindows(t *testing.T) {
	c := ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: testPSK,
		KCPSendWindow: 512, KCPRecvWindow: 8192}
	if err := c.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if c.KCPSendWindow != 512 || c.KCPRecvWindow != 8192 || c.KCPWindow != DefaultKCPWindow {
		t.Fatalf("split windows = send %d recv %d legacy %d", c.KCPSendWindow, c.KCPRecvWindow, c.KCPWindow)
	}
	bundle, err := c.EncodeBundle()
	if err != nil {
		t.Fatalf("EncodeBundle: %v", err)
	}
	got, err := DecodeBundle(bundle)
	if err != nil {
		t.Fatalf("DecodeBundle: %v", err)
	}
	if got.KCPSendWindow != 512 || got.KCPRecvWindow != 8192 {
		t.Fatalf("bundle lost split windows: send %d recv %d", got.KCPSendWindow, got.KCPRecvWindow)
	}
	for _, tc := range []struct{ send, recv int }{{15, 4096}, {1024, 15}, {1024, 70000}} {
		s := ServerConfig{Listen: "127.0.0.1", CertFile: "c", KeyFile: "k", ClientPin: "p", PSK: testPSK,
			KCPSendWindow: tc.send, KCPRecvWindow: tc.recv}
		if err := s.Normalize(); err == nil {
			t.Fatalf("expected error for send=%d recv=%d", tc.send, tc.recv)
		}
	}
}

func TestTxBytesPerSec(t *testing.T) {
	if got := txBytesPerSec(1000); got != 125000 {
		t.Fatalf("txBytesPerSec(1000) = %d, want 125000", got)
	}
	if got := txBytesPerSec(0); got != 0 {
		t.Fatalf("txBytesPerSec(0) = %d, want 0", got)
	}
}

// TestPSKRequired checks that both configs reject a missing or malformed PSK.
func TestPSKRequired(t *testing.T) {
	bad := []string{"", "not-base64!!", "c2hvcnQ="} // empty, invalid base64, 5 bytes
	for _, psk := range bad {
		c := ClientConfig{Server: "127.0.0.1:4000", CertPin: "x", ClientCert: "c", ClientKey: "k", PSK: psk}
		if err := c.Normalize(); err == nil {
			t.Fatalf("ClientConfig accepted bad psk %q", psk)
		}
		s := ServerConfig{Listen: "127.0.0.1", CertFile: "c", KeyFile: "k", ClientPin: "p", PSK: psk}
		if err := s.Normalize(); err == nil {
			t.Fatalf("ServerConfig accepted bad psk %q", psk)
		}
	}
	gen, err := GeneratePSK()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePSK(gen); err != nil {
		t.Fatalf("GeneratePSK produced invalid psk: %v", err)
	}
}