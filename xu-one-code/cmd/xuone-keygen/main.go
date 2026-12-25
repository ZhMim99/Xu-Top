// xuone-keygen prepares the server directory: it generates the self-signed
// ECDSA certificates (server + client), pins them, writes config.json and
// prints the client install bundle.
package main

import (
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ZhMim99/Xu-One/internal/tunnel"
)

func main() {
	os.Exit(run())
}

func run() int {
	dir := flag.String("dir", "/etc/xu-one", "server config directory")
	listen := flag.String("listen", "", "IPv4/IPv6 address the server binds its raw socket to (default: auto-detect a global unicast address)")
	port := flag.Int("port", tunnel.DefaultServerPort, "fake-TCP port")
	socks := flag.String("socks", tunnel.DefaultSocksListen, "SOCKS5 listen address written into the client bundle")
	mtu := flag.Int("mtu", tunnel.DefaultMTU, "KCP MTU written into server config and client bundle")
	maxSessions := flag.Int("max-sessions", tunnel.DefaultMaxSessions, "max concurrent KCP sessions")
	fecData := flag.Int("fec-data", tunnel.DefaultFECData, "KCP FEC data shards written to both ends (use -fec-parity 0 to disable FEC)")
	fecParity := flag.Int("fec-parity", tunnel.DefaultFECParity, "KCP FEC parity shards written to both ends")
	kcpWindow := flag.Int("kcp-window", tunnel.DefaultKCPWindow, "legacy combined KCP window in segments (fallback when a split window is 0)")
	kcpSendWindow := flag.Int("kcp-send-window", tunnel.DefaultKCPSendWindow, "KCP send window in segments written to both ends (bounds sender backlog)")
	kcpRecvWindow := flag.Int("kcp-recv-window", tunnel.DefaultKCPRecvWindow, "KCP receive window in segments written to both ends")
	txRate := flag.Int("tx-rate-kbps", 0, "server->client pacing in kbit/s written to the server config (0 = unlimited)")
	sessionPool := flag.Int("session-pool", tunnel.DefaultSessionPool, "client session pool size written into the client bundle (1..8)")
	force := flag.Bool("force", false, "regenerate certificates even if they already exist")
	pskFlag := flag.String("psk", "", "base64 32-byte pre-shared key for KCP AEAD + SYN pre-auth (default: keep the existing psk in <dir>/config.json, otherwise generate a new one)")
	flag.Parse()

	if err := os.MkdirAll(*dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", *dir, err)
		return 1
	}

	listenIP := *listen
	if listenIP == "" {
		ip, err := tunnel.AutodetectListenIP()
		if err != nil {
			fmt.Fprintf(os.Stderr, "cannot auto-detect listen address: %v (pass -listen)\n", err)
			return 1
		}
		listenIP = ip.String()
	}
	if net.ParseIP(listenIP) == nil {
		fmt.Fprintf(os.Stderr, "-listen %q is not an IP address\n", listenIP)
		return 1
	}

	// Resolve the PSK before touching anything: -psk if given, else the psk
	// already present in <dir>/config.json (so re-running keygen to update
	// FEC/window settings keeps existing clients working), else a fresh one.
	psk := strings.TrimSpace(*pskFlag)
	cfgPath := filepath.Join(*dir, "config.json")
	if psk == "" {
		if raw, err := os.ReadFile(cfgPath); err == nil {
			var old tunnel.ServerConfig
			if json.Unmarshal(raw, &old) == nil && tunnel.ValidatePSK(strings.TrimSpace(old.PSK)) == nil {
				psk = strings.TrimSpace(old.PSK)
			}
		}
	}
	if psk == "" {
		gen, err := tunnel.GeneratePSK()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		psk = gen
	}
	if err := tunnel.ValidatePSK(psk); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	serverCert := filepath.Join(*dir, "server.crt")
	serverKey := filepath.Join(*dir, "server.key")
	clientCert := filepath.Join(*dir, "client.crt")
	clientKey := filepath.Join(*dir, "client.key")

	if *force || !fileExists(serverCert) || !fileExists(serverKey) {
		c, k, err := tunnel.GenerateCert("xu-one-server", x509.ExtKeyUsageServerAuth)
		if err != nil {
			fmt.Fprintf(os.Stderr, "generate server certificate: %v\n", err)
			return 1
		}
		if err := writeFile(serverCert, c, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		if err := writeFile(serverKey, k, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}
	if *force || !fileExists(clientCert) || !fileExists(clientKey) {
		c, k, err := tunnel.GenerateCert("xu-one-client", x509.ExtKeyUsageClientAuth)
		if err != nil {
			fmt.Fprintf(os.Stderr, "generate client certificate: %v\n", err)
			return 1
		}
		if err := writeFile(clientCert, c, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		if err := writeFile(clientKey, k, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}

	serverCertPEM, err := os.ReadFile(serverCert)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", serverCert, err)
		return 1
	}
	clientCertPEM, err := os.ReadFile(clientCert)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", clientCert, err)
		return 1
	}
	clientKeyPEM, err := os.ReadFile(clientKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", clientKey, err)
		return 1
	}
	serverPin, err := tunnel.CertPin(serverCertPEM)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server pin: %v\n", err)
		return 1
	}
	clientPin, err := tunnel.CertPin(clientCertPEM)
	if err != nil {
		fmt.Fprintf(os.Stderr, "client pin: %v\n", err)
		return 1
	}

	sc := tunnel.ServerConfig{
		Listen:        listenIP,
		Port:          *port,
		CertFile:      serverCert,
		KeyFile:       serverKey,
		ClientPin:     clientPin,
		MTU:           *mtu,
		MaxSessions:   *maxSessions,
		FECData:       *fecData,
		FECParity:     *fecParity,
		KCPWindow:     *kcpWindow,
		KCPSendWindow: *kcpSendWindow,
		KCPRecvWindow: *kcpRecvWindow,
		TxRateKBps:    *txRate,
		PSK:           psk,
	}
	if err := sc.Normalize(); err != nil {
		fmt.Fprintf(os.Stderr, "server config: %v\n", err)
		return 1
	}
	rawCfg, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if err := writeFile(filepath.Join(*dir, "config.json"), append(rawCfg, '\n'), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	cc := tunnel.ClientConfig{
		Server:        net.JoinHostPort(listenIP, strconv.Itoa(*port)),
		CertPin:       serverPin,
		ClientCert:    string(clientCertPEM),
		ClientKey:     string(clientKeyPEM),
		SocksListen:   *socks,
		MTU:           *mtu,
		FECData:       *fecData,
		FECParity:     *fecParity,
		KCPWindow:     *kcpWindow,
		KCPSendWindow: *kcpSendWindow,
		KCPRecvWindow: *kcpRecvWindow,
		// Client->server pacing is left unlimited by default; the server-side
		// tx_rate_kbps (downlink) is the one that matters for browsing/video.
		TxRateKBps:  0,
		SessionPool: *sessionPool,
		PSK:         psk,
	}
	if err := cc.Normalize(); err != nil {
		fmt.Fprintf(os.Stderr, "client config: %v\n", err)
		return 1
	}
	bundle, err := cc.EncodeBundle()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	bundlePath := filepath.Join(*dir, "client-bundle.txt")
	if err := writeFile(bundlePath, []byte(bundle+"\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	fmt.Printf("server_listen=%s\n", cc.Server)
	fmt.Printf("fec=%d/%d\n", sc.FECData, sc.FECParity)
	fmt.Printf("kcp_window=%d kcp_send_window=%d kcp_recv_window=%d\n", sc.KCPWindow, sc.KCPSendWindow, sc.KCPRecvWindow)
	fmt.Printf("tx_rate_kbps=%d\n", sc.TxRateKBps)
	fmt.Printf("session_pool=%d\n", cc.SessionPool)
	fmt.Printf("psk_configured=true (in config.json and bundle; keep it secret)\n")
	fmt.Printf("server_cert_pin=%s\n", serverPin)
	fmt.Printf("client_cert_pin=%s\n", clientPin)
	fmt.Printf("config=%s\n", filepath.Join(*dir, "config.json"))
	fmt.Printf("bundle_file=%s\n", bundlePath)
	fmt.Printf("BUNDLE=%s\n", bundle)
	return 0
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}
