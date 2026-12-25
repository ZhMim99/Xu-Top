package tunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// GenerateCert creates a self-signed ECDSA P-256 certificate for the given
// extended key usage (ExtKeyUsageServerAuth or ExtKeyUsageClientAuth) and
// returns PEM-encoded certificate and PKCS#8 private key.
func GenerateCert(commonName string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName, Organization: []string{"Xu-One"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
	return certPEM, keyPEM, nil
}

// CertPin returns base64(SHA-256(DER(certificate))) for a PEM certificate.
// Pin = SHA-256 of the DER certificate; X509KeyPair/PEM encoding is not
// canonical, so the hash is always taken over the DER bytes.
func CertPin(certPEM []byte) (string, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("no CERTIFICATE block in PEM")
	}
	sum := sha256.Sum256(block.Bytes)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

func pinMatches(certDER []byte, pin string) bool {
	sum := sha256.Sum256(certDER)
	got := base64.StdEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(pin)) == 1
}

// ServerTLSConfig builds a TLS 1.3 server config that requires a client
// certificate whose SHA-256 fingerprint equals clientPin.
func ServerTLSConfig(certPEM, keyPEM []byte, clientPin string) (*tls.Config, error) {
	if clientPin == "" {
		return nil, errors.New("empty client pin")
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load server certificate: %w", err)
	}
	if _, err := CertPin(certPEM); err != nil {
		return nil, fmt.Errorf("server certificate: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// RequireAnyClientCert makes the client send a certificate; the chain
		// is not verified against a CA because authentication is exact
		// certificate pinning in VerifyPeerCertificate below.
		ClientAuth: tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 || !pinMatches(rawCerts[0], clientPin) {
				return errors.New("client certificate does not match the pinned fingerprint")
			}
			return nil
		},
	}, nil
}

// ClientTLSConfig builds a TLS 1.3 client config that presents the client
// certificate and accepts the server only if its certificate fingerprint
// equals serverPin.
func ClientTLSConfig(certPEM, keyPEM []byte, serverPin string) (*tls.Config, error) {
	if serverPin == "" {
		return nil, errors.New("empty server pin")
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// Standard chain verification is skipped on purpose: the server
		// certificate is self-signed, and it is authenticated by exact
		// certificate pinning in VerifyPeerCertificate instead.
		InsecureSkipVerify: true, //nolint:gosec // replaced by VerifyPeerCertificate pinning
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 || !pinMatches(rawCerts[0], serverPin) {
				return errors.New("server certificate does not match the pinned fingerprint")
			}
			return nil
		},
	}, nil
}