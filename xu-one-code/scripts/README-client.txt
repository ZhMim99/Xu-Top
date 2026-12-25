Xu-One Windows client package (v0.6.0-port1+)
================================================
Contents:
  xuone-client.exe                SOCKS5 client (ported kcp-over-tcp v1.6.1 engine: FakeTCP via Npcap + KCP brutal + TLS 1.3 camouflage + smux)
  kcp.yaml                        client config (server, PSK, MTU 1350, Brutal 300 Mbps, SOCKS5 127.0.0.1:1081)
  xu-one-clash.yaml               example FlClash/Mihomo profile
  install-client.ps1              legacy installer (v0.4.x config.json flow)
  LICENSE                         GNU AGPL-3.0 (combined work)
  LICENSE-Xu-One-MIT              original MIT notice for self-written Xu-One parts
  THIRD_PARTY_NOTICES.md          attribution for kcp-over-tcp (AGPL-3.0) and other components

Runtime requirement (v0.6.0-port1+):
  Npcap must be installed (wpcap.dll). WinDivert is only used by legacy v0.4.x binaries.

Manual run (Administrator PowerShell):
  xuone-client.exe --version
  xuone-client.exe -config "C:\Program Files\XuOne-2\kcp.yaml"
  SOCKS5 listens on 127.0.0.1:1081 (see kcp.yaml socks5.listen)

License:
  v0.6.0-port1 and later include code ported from kcp-over-tcp v1.6.1
  (https://github.com/filefox/kcp-over-tcp), licensed AGPL-3.0. The combined
  work is distributed under AGPL-3.0; see LICENSE and THIRD_PARTY_NOTICES.md.