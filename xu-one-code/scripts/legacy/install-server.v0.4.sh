#!/usr/bin/env bash
# Xu-One server installer (Debian/Ubuntu, systemd, iptables/ip6tables).
#
#   bash install-server.sh [--version v0.1.0] [--listen IP] [--port 4000]
#                          [--socks 127.0.0.1:1080] [--binary-dir DIR]
#                          [--rotate-keys] [--no-firewall]
#   bash install-server.sh --bundle            # print the client bundle again
#   bash install-server.sh --uninstall [--purge]
#
# Must be run as root. Safe to re-run (idempotent).
set -euo pipefail

REPO="ZhMim99/Xu-One"
CONF_DIR="/etc/xu-one"
BIN_DIR="/usr/local/bin"
UNIT_DIR="/etc/systemd/system"
SERVICE="xu-one"
FW_SERVICE="xu-one-firewall"

VERSION="latest"
LISTEN_IP=""
PORT="4000"
SOCKS="127.0.0.1:1080"
BINARY_DIR=""
ROTATE_KEYS=0
ACTION="install"
PURGE=0
NO_FIREWALL=0

log() { printf '[xu-one] %s\n' "$*"; }
die() { printf '[xu-one] ERROR: %s\n' "$*" >&2; exit 1; }

usage() { sed -n '2,11p' "$0"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --version)     VERSION="${2:?--version needs a value}"; shift 2 ;;
    --listen)      LISTEN_IP="${2:?--listen needs a value}"; shift 2 ;;
    --port)        PORT="${2:?--port needs a value}"; shift 2 ;;
    --socks)       SOCKS="${2:?--socks needs a value}"; shift 2 ;;
    --binary-dir)  BINARY_DIR="${2:?--binary-dir needs a value}"; shift 2 ;;
    --rotate-keys) ROTATE_KEYS=1; shift ;;
    --no-firewall) NO_FIREWALL=1; shift ;;
    --bundle)      ACTION="bundle"; shift ;;
    --uninstall)   ACTION="uninstall"; shift ;;
    --purge)       PURGE=1; shift ;;
    -h|--help)     usage; exit 0 ;;
    *)             die "unknown argument: $1 (try --help)" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || die "must be run as root (use: sudo bash $0 ...)"

if [ "$ACTION" = "bundle" ]; then
  [ -f "$CONF_DIR/client-bundle.txt" ] || die "$CONF_DIR/client-bundle.txt not found; run the installer first"
  cat "$CONF_DIR/client-bundle.txt"
  exit 0
fi

remove_firewall_rules() {
  if [ -x "$CONF_DIR/firewall.sh" ]; then
    "$CONF_DIR/firewall.sh" down || true
  fi
}

if [ "$ACTION" = "uninstall" ]; then
  log "stopping and disabling services"
  systemctl disable --now "$SERVICE" 2>/dev/null || true
  systemctl disable --now "$FW_SERVICE" 2>/dev/null || true
  remove_firewall_rules
  rm -f "$UNIT_DIR/$SERVICE.service" "$UNIT_DIR/$FW_SERVICE.service"
  systemctl daemon-reload || true
  rm -f "$BIN_DIR/xuone-server" "$BIN_DIR/xuone-keygen" "$BIN_DIR/xuone-client"
  log "removed $BIN_DIR/xuone-{server,keygen,client} and systemd units"
  if [ "$PURGE" = 1 ]; then
    rm -rf "$CONF_DIR"
    log "removed $CONF_DIR (keys, config, bundle)"
  else
    log "kept $CONF_DIR (keys, config, bundle). Re-run with --purge to delete it."
  fi
  log "uninstall done"
  exit 0
fi

# ---------------------------------------------------------------------------
# install
# ---------------------------------------------------------------------------
[ -d /run/systemd/system ] || die "systemd is required (this installer targets Debian/Ubuntu)"

case "$(uname -m)" in
  x86_64|amd64)  ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) die "unsupported architecture: $(uname -m) (supported: x86_64, aarch64)" ;;
esac

if [ -z "$BINARY_DIR" ] && [ "$VERSION" = "latest" ]; then
  command -v curl >/dev/null 2>&1 || die "curl is required to download releases (or pass --binary-dir)"
  # NOTE: no -L here: with -L curl follows the redirect and %{redirect_url} becomes empty.
  VERSION="$(curl -fsS --connect-timeout 20 -o /dev/null -w '%{redirect_url}' "https://github.com/${REPO}/releases/latest" | sed -n 's#.*/tag/##p')"
  [ -n "$VERSION" ] || die "could not resolve the latest release of ${REPO} (pass --version vX.Y.Z explicitly, or use --binary-dir)"
fi
log "architecture=${ARCH} version=${VERSION}"

fetch_bin() { # $1 = asset name, $2 = destination path
  local name="$1" dest="$2"
  if [ -n "$BINARY_DIR" ]; then
    [ -f "$BINARY_DIR/$name" ] || die "missing $BINARY_DIR/$name"
    install -m 0755 "$BINARY_DIR/$name" "$dest"
    return 0
  fi
  local url="https://github.com/${REPO}/releases/download/${VERSION}/${name}"
  local tmp
  tmp="$(mktemp -d)"
  log "downloading $url"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 --connect-timeout 20 -o "$tmp/$name" "$url" || { rm -rf "$tmp"; die "download failed: $url (copy binaries over scp and use --binary-dir as a fallback)"; }
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$tmp/$name" "$url" || { rm -rf "$tmp"; die "download failed: $url"; }
  else
    die "neither curl nor wget is available"
  fi
  install -m 0755 "$tmp/$name" "$dest"
  rm -rf "$tmp"
}

log "installing binaries into $BIN_DIR"
fetch_bin "xuone-server-linux-${ARCH}" "$BIN_DIR/xuone-server"
fetch_bin "xuone-keygen-linux-${ARCH}" "$BIN_DIR/xuone-keygen"

# ---- keys, config, client bundle ------------------------------------------
mkdir -p "$CONF_DIR"
chmod 0700 "$CONF_DIR"
# Run keygen when there is no config yet, on --rotate-keys, or when an older
# config (v0.2.0) has no psk field yet (v0.3.0 requires a PSK). keygen keeps
# existing certificates and, on upgrade, generates a new psk and bundle.
if [ ! -f "$CONF_DIR/config.json" ] || [ "$ROTATE_KEYS" = 1 ] || ! grep -q '"psk"' "$CONF_DIR/config.json"; then
  log "generating certificates, config and client bundle (xuone-keygen)"
  kg_args=(-dir "$CONF_DIR" -port "$PORT" -socks "$SOCKS")
  [ -n "$LISTEN_IP" ] && kg_args+=(-listen "$LISTEN_IP")
  [ "$ROTATE_KEYS" = 1 ] && kg_args+=(-force)
  out="$("$BIN_DIR/xuone-keygen" "${kg_args[@]}")"
  printf '%s\n' "$out" > "$CONF_DIR/keygen.out"
  chmod 0600 "$CONF_DIR/keygen.out"
  printf '%s\n' "$out"
else
  log "kept existing $CONF_DIR/config.json and certificates (use --rotate-keys to regenerate)"
fi
[ -f "$CONF_DIR/config.json" ] || die "keygen did not produce $CONF_DIR/config.json"

# ---- kernel RST suppression ------------------------------------------------
# The real TCP stack on the server has no socket on $PORT, so it answers every
# tunnel packet with a RST. xuone ignores RSTs, but dropping them keeps the
# wire clean and avoids "connection refused" resets from middleboxes.
cat > "$CONF_DIR/firewall.sh" <<EOF
#!/bin/sh
# Xu-One: drop kernel-generated TCP RST packets whose source port is the
# fake-TCP port. Undo with: $CONF_DIR/firewall.sh down
PORT=$PORT
apply() {
  for t in iptables ip6tables; do
    command -v "\$t" >/dev/null 2>&1 || continue
    "\$t" -w 5 -C OUTPUT -p tcp --sport "\$PORT" --tcp-flags RST RST -j DROP 2>/dev/null || \\
      "\$t" -w 5 -I OUTPUT -p tcp --sport "\$PORT" --tcp-flags RST RST -j DROP
  done
}
remove() {
  for t in iptables ip6tables; do
    command -v "\$t" >/dev/null 2>&1 || continue
    while "\$t" -w 5 -C OUTPUT -p tcp --sport "\$PORT" --tcp-flags RST RST -j DROP 2>/dev/null; do
      "\$t" -w 5 -D OUTPUT -p tcp --sport "\$PORT" --tcp-flags RST RST -j DROP
    done
  done
}
case "\$1" in
  up)   apply ;;
  down) remove ;;
  *)    echo "usage: \$0 up|down" >&2; exit 2 ;;
esac
EOF
chmod 0755 "$CONF_DIR/firewall.sh"

if [ "$NO_FIREWALL" = 0 ]; then
  cat > "$UNIT_DIR/$FW_SERVICE.service" <<EOF
[Unit]
Description=Xu-One fake-TCP RST suppression (iptables/ip6tables OUTPUT rules)
Documentation=https://github.com/${REPO}
DefaultDependencies=no
After=network-pre.target
Before=network.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$CONF_DIR/firewall.sh up
ExecStop=$CONF_DIR/firewall.sh down

[Install]
WantedBy=multi-user.target
EOF
fi

cat > "$UNIT_DIR/$SERVICE.service" <<EOF
[Unit]
Description=Xu-One server (SOCKS5 over FakeTCP + KCP + TLS 1.3)
Documentation=https://github.com/${REPO}
After=network-online.target
Wants=network-online.target
ConditionPathExists=$CONF_DIR/config.json

[Service]
Type=simple
ExecStart=$BIN_DIR/xuone-server -config $CONF_DIR/config.json
Restart=always
RestartSec=3
LimitNOFILE=65535
# root keeps CAP_NET_RAW for the raw ip6:tcp/ip4:tcp socket
User=root
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictNamespaces=true
LockPersonality=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_NETLINK AF_UNIX
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
if [ "$NO_FIREWALL" = 0 ]; then
  systemctl enable --now "$FW_SERVICE"
fi
systemctl enable "$SERVICE" >/dev/null 2>&1 || true
systemctl restart "$SERVICE"

sleep 2
if ! systemctl is-active --quiet "$SERVICE"; then
  log "service failed to start; last journal lines:"
  journalctl -u "$SERVICE" -n 30 --no-pager || true
  die "$SERVICE is not active"
fi
log "service $SERVICE is active"

BUNDLE="$(cat "$CONF_DIR/client-bundle.txt")"
SERVER_LISTEN="$(sed -n 's/^server_listen=//p' "$CONF_DIR/keygen.out" 2>/dev/null || true)"

cat <<EOF

==================== Xu-One server is up ====================
server        : ${SERVER_LISTEN:-see $CONF_DIR/config.json}
service       : systemctl status $SERVICE   |   journalctl -u $SERVICE -f
config dir    : $CONF_DIR   (server.key / client.key are secret, mode 0600)
bundle file   : $CONF_DIR/client-bundle.txt

--- Windows client one-click install (Administrator PowerShell) ---
irm https://raw.githubusercontent.com/${REPO}/main/scripts/install-client.ps1 -OutFile \$env:TEMP\\install-client.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File \$env:TEMP\\install-client.ps1 -Bundle "$BUNDLE"

--- cloud firewall ---
Make sure TCP port $PORT inbound is allowed from the internet (the raw socket
does not show up in "ss -ltn"; that is expected). Also allow UDP port $PORT
if your provider filters UDP by default (Xu-One sends over raw TCP, not UDP).

--- undo ---
bash install-server.sh --uninstall           # stop service, remove units, rules, binaries, keep $CONF_DIR
bash install-server.sh --uninstall --purge   # also delete $CONF_DIR (keys, config, bundle)
$CONF_DIR/firewall.sh down                   # remove the OUTPUT RST-drop rules only
============================================================
EOF