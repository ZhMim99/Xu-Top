package tunnel

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestBundleRoundTrip(t *testing.T) {
	certPEM, keyPEM, err := GenerateCert("xu-one-client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatal(err)
	}
	cfg := ClientConfig{
		Server:     "[2407:d840:21:114:514::60]:4000",
		CertPin:    "cGlu",
		ClientCert: string(certPEM),
		ClientKey:  string(keyPEM),
		PSK:        testPSK,
	}
	bundle, err := cfg.EncodeBundle()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if got.Server != cfg.Server || got.CertPin != cfg.CertPin || got.SocksListen != DefaultSocksListen || got.MTU != DefaultMTU || got.PSK != testPSK {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if _, err := DecodeBundle("not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid bundle")
	}
}

func TestRequestRoundTrip(t *testing.T) {
	cases := []struct {
		atyp byte
		addr []byte
		port uint16
		want string
	}{
		{AtypIPv4, []byte{93, 184, 216, 34}, 443, "93.184.216.34:443"},
		{AtypIPv6, netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946").AsSlice(), 80, "[2606:2800:220:1:248:1893:25c8:1946]:80"},
		{AtypDomain, []byte("example.com"), 8443, "example.com:8443"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		if err := WriteRequest(&buf, c.atyp, c.addr, c.port); err != nil {
			t.Fatalf("write %v: %v", c.want, err)
		}
		atyp, addr, port, err := ReadRequest(&buf)
		if err != nil {
			t.Fatalf("read %v: %v", c.want, err)
		}
		if got := HostPort(atyp, addr, port); got != c.want {
			t.Fatalf("got %q want %q", got, c.want)
		}
	}
	if err := WriteRequest(io.Discard, AtypDomain, nil, 80); err == nil {
		t.Fatal("expected error for empty domain")
	}
	if _, _, _, err := ReadRequest(bytes.NewReader([]byte{9, 1, 2})); err == nil {
		t.Fatal("expected error for bad atyp")
	}
}

// TestTLSMutualPinning runs a full TLS 1.3 handshake over net.Pipe with
// pinned server and client certificates and checks both the happy path and
// that a wrong pin makes the handshake fail.
func TestTLSMutualPinning(t *testing.T) {
	sCert, sKey, err := GenerateCert("xu-one-server", x509.ExtKeyUsageServerAuth)
	if err != nil {
		t.Fatal(err)
	}
	cCert, cKey, err := GenerateCert("xu-one-client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatal(err)
	}
	sPin, err := CertPin(sCert)
	if err != nil {
		t.Fatal(err)
	}
	cPin, err := CertPin(cCert)
	if err != nil {
		t.Fatal(err)
	}

	handshake := func(clientServerPin string, serverClientPin string) error {
		sc, err := ServerTLSConfig(sCert, sKey, serverClientPin)
		if err != nil {
			return err
		}
		cc, err := ClientTLSConfig(cCert, cKey, clientServerPin)
		if err != nil {
			return err
		}
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		_ = a.SetDeadline(time.Now().Add(5 * time.Second))
		_ = b.SetDeadline(time.Now().Add(5 * time.Second))
		srv := tls.Server(a, sc)
		cli := tls.Client(b, cc)
		done := make(chan error, 1)
		go func() {
			err := srv.Handshake()
			if err == nil {
				buf := make([]byte, 5)
				_, err = io.ReadFull(srv, buf)
				if err == nil && string(buf) != "hello" {
					err = io.ErrUnexpectedEOF
				}
			}
			done <- err
		}()
		if herr := cli.Handshake(); herr != nil {
			_ = a.Close()
			_ = b.Close()
			<-done
			return herr
		}
		if _, err := cli.Write([]byte("hello")); err != nil {
			_ = a.Close()
			<-done
			return err
		}
		err = <-done
		_ = cli.Close()
		_ = srv.Close()
		return err
	}

	if err := handshake(sPin, cPin); err != nil {
		t.Fatalf("valid pins: handshake failed: %v", err)
	}
	if err := handshake("d3JvbmcgcGlu", cPin); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("wrong server pin: expected pinning error, got %v", err)
	}
	if err := handshake(sPin, "d3JvbmcgcGlu"); err == nil {
		t.Fatal("wrong client pin: expected handshake failure")
	}
}