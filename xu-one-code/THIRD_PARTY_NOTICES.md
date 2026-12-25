# Third-party notices and license history

Xu-One v0.6.0-port1 and later versions include a ported copy of the
[**kcp-over-tcp**](https://github.com/filefox/kcp-over-tcp) transport engine
(version v1.6.1, source archive provided by the project owner).

## kcp-over-tcp

- Upstream project: <https://github.com/filefox/kcp-over-tcp>
- Upstream license: **GNU Affero General Public License v3.0** (`LICENSE`)
- Vendored/ported locations:
  - `internal/kco/` — engine packages (FakeTCP, rawlink, packet, crypto,
    tunnel, SOCKS5/VLESS/HTTP inbounds, config, firewall, ...)
  - `internal/kcoapp/` — upstream command-line entry point adapted into a
    library; only the `Run` entry point was exported and the command name was
    changed for the Xu-One wrappers
  - `internal/kco/kcpgo/` — the kcp-over-tcp fork of `xtaci/kcp-go/v5`
    v5.7.12 (originally MIT); its upstream module path was rewritten to this
    module so the original MIT `third_party/kcp-go` fork used by legacy
    Xu-One code can remain side by side
- Modifications for Xu-One:
  - import paths rewritten to `github.com/ZhMim99/Xu-One/internal/kco/...`;
  - `cmd/xuone-client` and `cmd/xuone-server` are thin wrappers that keep the
    `-config`/`-c` command-line shape and default client/server role; the
    client wrapper also writes rotated diagnostic logs;
  - Windows firewall suppression rules renamed from `kcp-over-tcp-in/out` to
    `xuone-in/out` so Xu-One and an installed kcp-over-tcp client do not
    overwrite each other's rules;
  - new YAML configuration files (`kcp.yaml` on both ends), MTU 1350,
    KCP windows 4096, Brutal mode, 300 Mbps, auto-tune enabled, FEC disabled.

Because this is a derivative work combining Xu-One code with AGPL-3.0 code,
**the combined repository and distributed binaries are licensed under
AGPL-3.0** (see `LICENSE`). The original, self-written Xu-One code that was
previously released under MIT remains available under the MIT terms preserved
in `LICENSE-Xu-One-MIT`; recipients of this repository receive the combined
work under AGPL-3.0.

## Xu (merged UDP tunnel project)

- Upstream project: <https://github.com/ZhMim99/Xu> (same author as Xu-One)
- Merged version: **v0.7.2**, copied unmodified into `xu/` as a nested Go
  module (module path `xu` kept unchanged so future upstream syncs stay
  trivial). The root Xu-One module does not import it; `xu` builds its own
  `xu` binary (client + server) from `xu/cmd/xu`.
- Own-code license: **MIT** (`xu/LICENSE`, "Xu contributors").
- Binary licensing note: the `xu` binary links
  `github.com/sagernet/sing` and `github.com/sagernet/sing-quic`
  (**GPL-3.0-or-later**), so the combined `xu` binary is GPL-3.0-or-later
  even though Xu's own source files are MIT. This is compatible with the
  repository-wide AGPL-3.0 (GPLv3/AGPLv3 combination is explicitly permitted).
- Xu-One modifications to the vendored `xu/` copy (kept minimal; see `git log`):
  - `internal/client/auto.go` + `client.go`: after switching to udpfec, a DATAGRAM echo watchdog
    (1/s probe, 8s silence = dead) falls back to QUIC and blocks re-upgrade for 15 min
    (`fecBlockUntil`); without it a broken udpfec session only recovered after the 15s
    stream-handshake timeout and the client kept re-switching every ~40s.
  - `internal/transport/auto_cc.go`: cap the auto congestion window at 1 MiB (`autoMaxCwnd`).
    With FEC repairing losses, BBR's STARTUP no longer sees loss and grew cwnd to ~12.5 MB,
    inflating RTT to 1-3 s and collapsing the session.
  - `internal/transport/quic.go`, `auto.go`, `internal/fecconn/fecconn.go`: enlarge UDP socket
    buffers (4 MiB) on the FEC path — quic-go only auto-tunes PacketConns that implement
    `syscall.Conn`, which the FEC wrapper is not (Windows default is 64 KiB).
  - `internal/client/client.go`: streams are wrapped in `tunnelStream`; `Close()` now also calls
    `CancelRead(0)` so unread receive data of aborted streams no longer pins the connection-level
    MAX_DATA flow-control window (quic-go's Stream.Close only closes the send side). Without this,
    Chrome seek-aborted streams leaked the window until no stream data (not even a 2-byte
    StatusOK) could be sent, while DATAGRAM probes kept flowing.
  - `internal/server/server.go`: symmetric `st.CancelRead(0)` after `handleRW` returns.
  - `internal/server/server.go` + `internal/client/auto.go` + `client.go`: `XU_AUTO_DEBUG`-gated
    connection stats and per-event logs (stream accepted / request / dial / response errors; off by
    default).
  - `cmd/xu/main.go`: version string `0.7.3-xuone.1`.
  - `internal/transport/rate_cc.go` (new file) + `internal/transport/quic.go` (`SetCC` `case "rate"`):
    `cc: rate` congestion control. Fixed mode (`down_mbps`/`up_mbps` > 0) reuses hysteria's brutal pacing
    with a 4 MiB cwnd cap (`rateCwndCap`); adaptive mode (value 0) is a self-built token-bucket pacer with a
    250 ms AIMD window driven by delivery rate, queueing RTT and QUIC loss, capped at 26 MB/s.
  - `internal/fecconn/fecconn.go`: `parityFor` unrecoverable-group target 0.5% → 2% (less parity overhead at
    5-6% loss); `XU_AUTO_DEBUG`-gated `xu fec[dbg]` send-side counters (off by default).
- Xu adds a second, independent UDP data path (QUIC + adaptive congestion
  control, SOCKS5 127.0.0.1:10808 by default). It does not replace or modify
  the Xu-One TCP main link (ported kcp-over-tcp engine).

## Other dependencies

- `github.com/xtaci/kcp-go/v5` — MIT (legacy fork retained at
  `third_party/kcp-go`; the kcp-over-tcp fork is under `internal/kco/kcpgo`)
- `github.com/xtaci/smux` — MIT
- `golang.org/x/crypto`, `golang.org/x/net`, `golang.org/x/sys` — BSD-3-Clause
- `github.com/google/gopacket` — BSD-3-Clause
- `github.com/juju/ratelimit` — LGPL-3.0
- `gopkg.in/yaml.v3` — MIT/Apache-2.0
- WinDivert 2.2.2 (legacy Windows packaging) — LGPLv3, unmodified
- Npcap — runtime requirement of the ported Windows client; not bundled
- `github.com/sagernet/sing`, `github.com/sagernet/sing-quic` — GPL-3.0-or-later (xu UDP path)
- `github.com/sagernet/quic-go` — MIT (xu UDP path)
- `github.com/metacubex/utls` — BSD-3-Clause (xu UDP path, via sing)
- `github.com/klauspost/reedsolomon`, `github.com/klauspost/cpuid/v2` — MIT (xu FEC)
- `github.com/andybalholm/brotli` — MIT; `github.com/klauspost/compress` — BSD-3-Clause/MIT (via sing)