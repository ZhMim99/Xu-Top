#!/usr/bin/env bash
# ============================================================================
# Xu-One 双协议服务端一键安装（全新 Debian/Ubuntu/CentOS 服务器，零交互）
#
#   协议 1: Xu-One TCP  — FakeTCP + KCP brutal + TLS 伪装 (xuone-server)
#   协议 2: Xu     UDP  — QUIC + 自适应拥塞控制        (xu server)
#
# 用法（root）:
#   bash install-server.sh                     # 默认: TCP 4000 + UDP 4433
#   bash <(curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/install-server.sh)
#
# 二进制来源（按优先级）:
#   --binary-dir DIR   使用本地预编译二进制 (xuone-server-linux-<arch>, xu-linux-<arch>)
#   --source [DIR]     从源码编译（DIR 为仓库根目录；省略则 git clone GitHub）
#   默认               先尝试 GitHub Release，失败自动回退源码编译
#
# 环境变量:
#   XUONE_PORT=4000    Xu-One TCP 端口        XU_PORT=4433      Xu UDP 端口
#   XUONE_MBPS=300     KCP brutal 带宽声明    XU_CC=rate        Xu 拥塞控制 (rate=自适应定速, 默认)
#   XU_TRANSPORT=auto  Xu 服务端通道         XU_CLIENT_TRANSPORT=udpfec  客户端通道(udpfec|quic|auto)
#   XUONE_PSK/XU_PSK   指定 PSK
#   XUONE_VER=vX.Y.Z   指定 Xu-One 版本      XU_VER=vX.Y.Z     指定 Xu 版本
#   XUONE_BRANCH=main  源码编译分支          XU_MIRROR=1       GitHub 加速镜像
#   XU_ADDR=1.2.3.4    客户端配置里填的服务器公网地址（默认自动探测）
#
# 子命令:
#   install-server.sh status      查看两个服务状态与版本
#   install-server.sh bundle      重新打印客户端配置（含 PSK，注意保密）
#   install-server.sh uninstall [--purge]   卸载（默认保留配置）
#
# 升级: 重跑 install 即升级二进制；已有配置/PSK/端口全部保留，客户端无需改动。
# 云安全组: 需放行 TCP 端口与 UDP 端口（脚本只改本机防火墙）。
# ============================================================================
set -euo pipefail
trap 'echo -e "\033[31m[xu-one] 脚本第 ${LINENO} 行执行失败（退出码 $?）\033[0m" >&2' ERR

REPO_ONE="ZhMim99/Xu-One"
REPO_XU="ZhMim99/Xu"
GO_MIN="1.27.5"
GO_DL_VER="go1.27.5"

XUONE_PORT="${XUONE_PORT:-4000}"
XU_PORT="${XU_PORT:-4433}"
XUONE_MBPS="${XUONE_MBPS:-300}"
XU_CC="${XU_CC:-rate}"
XU_TRANSPORT="${XU_TRANSPORT:-auto}"
XU_CLIENT_TRANSPORT="${XU_CLIENT_TRANSPORT:-udpfec}"
XUONE_PSK="${XUONE_PSK:-}"
XU_PSK="${XU_PSK:-}"
XUONE_VER="${XUONE_VER:-}"
XU_VER="${XU_VER:-}"
XUONE_BRANCH="${XUONE_BRANCH:-main}"
MIRROR="${XU_MIRROR:-0}"
XU_ADDR="${XU_ADDR:-}"

CONF_ONE="/etc/xu-one"
CONF_XU="/etc/xu"
BIN_DIR="/usr/local/bin"
UNIT_DIR="/etc/systemd/system"
BUNDLE_DIR="$CONF_ONE/client-bundle"

BINARY_DIR=""
SOURCE_MODE=0
SOURCE_DIR=""
NO_FIREWALL=0
PURGE=0
ACTION="install"

RED='\033[31m'; GREEN='\033[32m'; YELLOW='\033[33m'; PLAIN='\033[0m'
info(){ echo -e "${GREEN}[xu-one]${PLAIN} $*"; }
warn(){ echo -e "${YELLOW}[xu-one]${PLAIN} $*"; }
die(){ echo -e "${RED}[xu-one] ERROR:${PLAIN} $*" >&2; exit 1; }

usage(){ sed -n '2,30p' "$0"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --binary-dir)  BINARY_DIR="${2:?--binary-dir 需要目录}"; shift 2 ;;
    --source)      SOURCE_MODE=1; if [ -n "${2:-}" ] && [ "${2#--}" = "$2" ]; then SOURCE_DIR="$2"; shift 2; else shift; fi ;;
    --no-firewall) NO_FIREWALL=1; shift ;;
    --addr)        XU_ADDR="${2:?--addr 需要地址}"; shift 2 ;;
    --port)        XUONE_PORT="${2:?}"; shift 2 ;;
    --udp-port)    XU_PORT="${2:?}"; shift 2 ;;
    --purge)       PURGE=1; shift ;;
    install|status|bundle|uninstall) ACTION="$1"; shift ;;
    -h|--help)     usage; exit 0 ;;
    *) die "未知参数: $1 (--help 查看用法)" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || die "请以 root 运行: sudo bash $0 ..."

# 包管理器安装（apt 必须先 update，否则旧索引里的版本在源上已 404）
pkg_install(){
  if command -v apt-get >/dev/null 2>&1; then
    apt-get update -qq >/dev/null 2>&1 || true
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$@" >/dev/null
  elif command -v dnf >/dev/null 2>&1; then dnf install -y -q "$@" >/dev/null
  elif command -v yum >/dev/null 2>&1; then yum install -y -q "$@" >/dev/null
  else return 1; fi
}

# 解 zip：有 unzip 用 unzip，没有则尝试 python3（不依赖装包）
extract_zip(){
  if command -v unzip >/dev/null 2>&1; then unzip -q -o "$1" -d "$2"; return $?; fi
  if command -v python3 >/dev/null 2>&1; then python3 -c 'import sys,zipfile; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])' "$1" "$2"; return $?; fi
  return 1
}

# ---------- 下载工具 ----------
DL=""
if command -v curl >/dev/null 2>&1; then DL=curl
elif command -v wget >/dev/null 2>&1; then DL=wget
else
  info "安装 curl..."
  pkg_install curl || die "无 curl/wget 且无法自动安装"; command -v curl >/dev/null 2>&1 || die "curl 安装失败"; DL=curl
fi

fetch(){ # fetch URL DEST
  if [ "$DL" = curl ]; then curl -fsSL --connect-timeout 15 --retry 2 -o "$2" "$1"
  else wget -q --timeout=20 -O "$2" "$1"; fi
}
fetch_text(){ if [ "$DL" = curl ]; then curl -fsSL --connect-timeout 10 "$1"; else wget -q --timeout=15 -O- "$1"; fi; }

gh_urls(){ # gh_urls <repo> <path-after-github.com> -> 直连+镜像候选
  local base="https://github.com/$1/$2"
  if [ "$MIRROR" = "1" ]; then
    echo "https://ghproxy.net/$base"
    echo "https://gh-proxy.com/$base"
    echo "$base"
  else
    echo "$base"
    echo "https://ghproxy.net/$base"
    echo "https://gh-proxy.com/$base"
  fi
}
fetch_gh(){ # fetch_gh <repo> <path> <dest>
  local u
  while read -r u; do
    if fetch "$u" "$3"; then return 0; fi
  done < <(gh_urls "$1" "$2")
  return 1
}
latest_ver(){ # latest_ver <repo>，不依赖 API（避免匿名限流）
  local t=""
  if [ "$DL" = curl ]; then
    t=$(curl -s -o /dev/null --connect-timeout 15 -w '%{redirect_url}' "https://github.com/$1/releases/latest" 2>/dev/null | sed -n 's#.*/tag/\([^/]*\)$#\1#p')
  else
    t=$(wget -S --spider --timeout=15 "https://github.com/$1/releases/latest" 2>&1 | sed -n 's#.*Location: .*/tag/\([^ ]*\).*#\1#p' | head -1 | tr -d '\r')
  fi
  if [ -n "$t" ]; then echo "$t"; return; fi
  t=$(fetch_text "https://api.github.com/repos/$1/releases/latest" 2>/dev/null | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  echo "$t"
}
rand_psk(){ head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 32; }
ts(){ date +%Y%m%d-%H%M%S; }

installed_one_ver(){ if [ -x "$BIN_DIR/xuone-server" ]; then "$BIN_DIR/xuone-server" --version 2>/dev/null | head -1; fi; }
installed_xu_ver(){ if [ -x "$BIN_DIR/xu" ]; then "$BIN_DIR/xu" version 2>/dev/null | head -1; fi; }

# ---------- 子命令 ----------
case "$ACTION" in
  status)
    info "Xu-One TCP: $(installed_one_ver)"
    systemctl is-active xu-one 2>/dev/null || true
    info "Xu UDP: $(installed_xu_ver)"
    systemctl is-active xu 2>/dev/null || true
    ss -ulnp 2>/dev/null | grep ":$XU_PORT" || true
    echo "管理: systemctl status xu-one xu | journalctl -u xu-one -u xu -f"
    exit 0 ;;
  bundle)
    [ -d "$BUNDLE_DIR" ] || die "$BUNDLE_DIR 不存在，请先运行 install"
    for f in "$BUNDLE_DIR/kcp.yaml" "$BUNDLE_DIR/xu-client.yaml"; do
      echo "===== $f ====="; cat "$f"; echo
    done
    exit 0 ;;
  uninstall)
    systemctl disable --now xu-one xu xu-one-firewall 2>/dev/null || true
    [ -x "$CONF_ONE/firewall.sh" ] && "$CONF_ONE/firewall.sh" down || true
    rm -f "$UNIT_DIR/xu-one.service" "$UNIT_DIR/xu.service" "$UNIT_DIR/xu-one-firewall.service"
    systemctl daemon-reload || true
    rm -f "$BIN_DIR/xuone-server" "$BIN_DIR/xu"
    if [ "$PURGE" = 1 ]; then rm -rf "$CONF_ONE" "$CONF_XU"; info "已删除配置目录"
    else info "保留 $CONF_ONE 与 $CONF_XU（--purge 可删除）"; fi
    info "卸载完成"
    exit 0 ;;
esac

# ---------- 环境检查 ----------
[ -d /run/systemd/system ] || die "需要 systemd（Debian/Ubuntu/CentOS 等主流发行版）"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "不支持的架构: $(uname -m)" ;;
esac
case "$XU_CC" in rate|auto|bbr|brutal|cubic) ;; *) die "XU_CC 仅支持 rate(默认,自适应定速)|auto|bbr|brutal|cubic" ;; esac
case "$XU_TRANSPORT" in auto|quic|udpfec) ;; *) die "XU_TRANSPORT 仅支持 auto|quic|udpfec" ;; esac
case "$XU_CLIENT_TRANSPORT" in auto|quic|udpfec) ;; *) die "XU_CLIENT_TRANSPORT 仅支持 udpfec|quic|auto" ;; esac

TMP="$(mktemp -d /tmp/xu-one-install.XXXXXX)"
cleanup(){ rm -rf "$TMP"; }
trap cleanup EXIT

# ---------- 源码编译 ----------
ensure_go(){
  local v=""
  if command -v go >/dev/null 2>&1; then
    v="$(go version | awk '{print $3}' | sed 's/^go//')"
    if [ "$(printf '%s\n' "$GO_MIN" "$v" | sort -V | head -1)" = "$GO_MIN" ]; then
      echo "go"; return 0
    fi
    warn "系统 Go $v 低于 $GO_MIN，安装 $GO_DL_VER 到 /usr/local/go" >&2
  fi
  if [ -x /usr/local/go/bin/go ]; then
    v="$(/usr/local/go/bin/go version | awk '{print $3}' | sed 's/^go//')"
    if [ "$(printf '%s\n' "$GO_MIN" "$v" | sort -V | head -1)" = "$GO_MIN" ]; then
      echo "/usr/local/go/bin/go"; return 0
    fi
  fi
  info "下载 $GO_DL_VER.linux-$ARCH ..." >&2
  local ok=0 u
  for u in "https://go.dev/dl/$GO_DL_VER.linux-$ARCH.tar.gz" "https://golang.google.cn/dl/$GO_DL_VER.linux-$ARCH.tar.gz"; do
    if fetch "$u" "$TMP/go.tgz"; then ok=1; break; fi
  done
  [ "$ok" = 1 ] || die "Go 下载失败（可改用 --binary-dir 上传预编译二进制）"
  [ -d /usr/local/go ] && mv /usr/local/go "/usr/local/go.old.$(ts)"
  tar -C /usr/local -xzf "$TMP/go.tgz"
  echo "/usr/local/go/bin/go"
}

build_from_source(){
  local src="$1"
  if [ -z "$src" ]; then
    command -v git >/dev/null 2>&1 || {
      info "安装 git..."
      pkg_install git || die "需要 git（自动安装失败）"
    }
    src="$TMP/src"
    info "克隆 $REPO_ONE ($XUONE_BRANCH) ..."
    local ok=0 u
    while read -r u; do
      if git clone --depth 1 --branch "$XUONE_BRANCH" "$u" "$src" 2>/dev/null; then ok=1; break; fi
      rm -rf "$src"
    done < <(gh_urls "$REPO_ONE" ".git")
    [ "$ok" = 1 ] || die "git clone 失败（v0.6.x 若尚未推送，请用 --source DIR 或 --binary-dir）"
  fi
  [ -f "$src/go.mod" ] || die "$src 不是 Xu-One 仓库根目录"
  [ -f "$src/xu/go.mod" ] || die "$src/xu 不存在（需要已合并 Xu 的仓库版本）"
  local go_bin; go_bin="$(ensure_go)"
  info "使用 $go_bin 编译..."
  export GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH"
  export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
  local ver="${XUONE_VER:-source-$(cd "$src" && git rev-parse --short HEAD 2>/dev/null || echo unknown)}"
  (cd "$src" && "$go_bin" build -trimpath -ldflags "-s -w -X main.version=$ver" -o "$TMP/xuone-server-linux-$ARCH" ./cmd/xuone-server) || die "xuone-server 编译失败"
  (cd "$src/xu" && "$go_bin" build -trimpath -ldflags "-s -w" -o "$TMP/xu-linux-$ARCH" ./cmd/xu) || die "xu 编译失败"
  BINARY_DIR="$TMP"
  info "编译完成: $ver"
}

# ---------- 获取二进制 ----------
if [ -n "$BINARY_DIR" ]; then
  [ -f "$BINARY_DIR/xuone-server-linux-$ARCH" ] || die "缺少 $BINARY_DIR/xuone-server-linux-$ARCH"
  [ -f "$BINARY_DIR/xu-linux-$ARCH" ] || die "缺少 $BINARY_DIR/xu-linux-$ARCH"
  info "使用本地二进制目录: $BINARY_DIR"
elif [ "$SOURCE_MODE" = 1 ]; then
  build_from_source "$SOURCE_DIR"
else
  info "查询最新 Release..."
  [ -n "$XUONE_VER" ] || XUONE_VER="$(latest_ver "$REPO_ONE")"
  REL_OK=0
  if [ -n "$XUONE_VER" ]; then
    info "Xu-One $XUONE_VER"
    if fetch_gh "$REPO_ONE" "releases/download/$XUONE_VER/xuone-server-linux-$ARCH" "$TMP/xuone-server-linux-$ARCH"; then
      # xu 优先取 Xu-One 自己的 Release 资产（= 本仓库 xu/ fork 的构建，含 UDP 修复）；
      # 老 Release 没有该资产时回退到上游 Xu 仓库的 Release。
      if ! fetch_gh "$REPO_ONE" "releases/download/$XUONE_VER/xu-linux-$ARCH.zip" "$TMP/xu.zip"; then
        [ -n "$XU_VER" ] || XU_VER="$(latest_ver "$REPO_XU")"
        [ -n "$XU_VER" ] && fetch_gh "$REPO_XU" "releases/download/$XU_VER/xu-linux-$ARCH.zip" "$TMP/xu.zip"
      fi
      if ! command -v unzip >/dev/null 2>&1 && ! command -v python3 >/dev/null 2>&1; then
        pkg_install unzip >/dev/null 2>&1 || pkg_install python3 >/dev/null 2>&1 || true
      fi
      if extract_zip "$TMP/xu.zip" "$TMP/xupkg"; then
        found="$(find "$TMP/xupkg" -name "xu-linux-$ARCH" -o -name "xu" | head -1)"
        if [ -n "$found" ]; then install -m 0755 "$found" "$TMP/xu-linux-$ARCH"; REL_OK=1; fi
      fi
    fi
  fi
  if [ "$REL_OK" = 1 ]; then
    BINARY_DIR="$TMP"
    info "Release 下载完成"
  else
    warn "Release 不可用（v0.6.x 可能尚未发布），回退源码编译..."
    build_from_source ""
  fi
fi

# ---------- 安装二进制（先备份旧版） ----------
mkdir -p "$CONF_ONE" "$CONF_XU" "$BIN_DIR"
chmod 0700 "$CONF_ONE" "$CONF_XU"
for b in xuone-server xu; do
  if [ -x "$BIN_DIR/$b" ]; then
    cp -a "$BIN_DIR/$b" "$BIN_DIR/$b.bak.$(ts)"
  fi
done
install -m 0755 "$BINARY_DIR/xuone-server-linux-$ARCH" "$BIN_DIR/xuone-server"
install -m 0755 "$BINARY_DIR/xu-linux-$ARCH" "$BIN_DIR/xu"
"$BIN_DIR/xuone-server" --version > "$CONF_ONE/version" 2>/dev/null || true
"$BIN_DIR/xu" version > "$CONF_XU/version" 2>/dev/null || true
info "已安装: $(installed_one_ver) / $(installed_xu_ver)"

# ---------- 配置（已有则保留，升级不动 PSK/端口） ----------
if [ -f "$CONF_ONE/kcp.yaml" ]; then
  info "保留现有 $CONF_ONE/kcp.yaml（升级不改 PSK/端口）"
  CUR_PORT_ONE="$(sed -n 's/^listen_addr: *".*:\([0-9]*\)"$/\1/p' "$CONF_ONE/kcp.yaml" | head -1)"
  [ -n "$CUR_PORT_ONE" ] && XUONE_PORT="$CUR_PORT_ONE"
else
  PSK_ONE="${XUONE_PSK:-$(rand_psk)}"
  umask 077
  cat > "$CONF_ONE/kcp.yaml" <<EOF
# Xu-One TCP 服务端（移植 kcp-over-tcp v1.6.1 引擎）
mode: server
psk: "$PSK_ONE"
cipher: aes-128-gcm
listen_addr: "[::]:$XUONE_PORT"
share_port: false
verify_checksum: true
pending_limit: 4096
pending_timeout: 5s
session_timeout: 90s
tls:
  enabled: true
  server_names:
    - "www.microsoft.com"
  fallback_addr: ""
kcp:
  mode: brutal
  mtu: 1350
  sndwnd: 4096
  rcvwnd: 4096
  data_shards: 0
  parity_shards: 0
  auto_fec: false
  bandwidth_mbps: $XUONE_MBPS
  max_bandwidth_mbps: $XUONE_MBPS
  auto_tune: true
  brutal_max_loss: 0.50
  brutal_burst_kb: 48
EOF
  chmod 0600 "$CONF_ONE/kcp.yaml"
  info "生成 $CONF_ONE/kcp.yaml (TCP $XUONE_PORT)"
fi

if [ -f "$CONF_XU/server.yaml" ]; then
  info "保留现有 $CONF_XU/server.yaml（升级不改 PSK/端口）"
  CUR_PORT_XU="$(sed -n 's/^listen: *".*:\([0-9]*\)"$/\1/p' "$CONF_XU/server.yaml" | head -1)"
  [ -n "$CUR_PORT_XU" ] && XU_PORT="$CUR_PORT_XU"
else
  PSK_XU="${XU_PSK:-$(rand_psk)}"
  umask 077
  {
    echo "# Xu UDP 服务端（QUIC + 自适应拥塞控制）"
    echo "listen: \"[::]:$XU_PORT\""
    echo "psk: \"$PSK_XU\""
    echo "auth_window: 30"
    echo "dial_timeout: 10"
    echo "cc: $XU_CC"
    # rate 档: down_mbps: 0 = 自适应（1-30MB/s AIMD）；brutal 档: 固定 Mbps
    if [ "$XU_CC" = brutal ]; then echo "down_mbps: ${XU_MBPS:-40}"; elif [ "$XU_CC" = rate ]; then echo "down_mbps: 0"; fi
    echo "transport: $XU_TRANSPORT"
  } > "$CONF_XU/server.yaml"
  chmod 0600 "$CONF_XU/server.yaml"
  info "生成 $CONF_XU/server.yaml (UDP $XU_PORT)"
fi

# ---------- RST 抑制（FakeTCP 必需） ----------
cat > "$CONF_ONE/firewall.sh" <<EOF
#!/bin/sh
# Xu-One: 丢弃内核为 FakeTCP 端口生成的 TCP RST。撤销: $CONF_ONE/firewall.sh down
PORT=$XUONE_PORT
apply() {
  for t in iptables ip6tables; do
    command -v "\$t" >/dev/null 2>&1 || continue
    "\$t" -w 5 -C OUTPUT -p tcp --sport "\$PORT" --tcp-flags RST RST -j DROP 2>/dev/null || \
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
  up) apply ;;
  down) remove ;;
  *) echo "usage: \$0 up|down" >&2; exit 2 ;;
esac
EOF
chmod 0755 "$CONF_ONE/firewall.sh"

# ---------- systemd ----------
cat > "$UNIT_DIR/xu-one-firewall.service" <<EOF
[Unit]
Description=Xu-One FakeTCP RST suppression (iptables/ip6tables OUTPUT)
DefaultDependencies=no
After=network-pre.target
Before=network.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$CONF_ONE/firewall.sh up
ExecStop=$CONF_ONE/firewall.sh down

[Install]
WantedBy=multi-user.target
EOF

cat > "$UNIT_DIR/xu-one.service" <<EOF
[Unit]
Description=Xu-One TCP server (FakeTCP + KCP brutal + TLS camouflage)
Documentation=https://github.com/$REPO_ONE
After=network-online.target xu-one-firewall.service
Wants=network-online.target
ConditionPathExists=$CONF_ONE/kcp.yaml

[Service]
Type=simple
ExecStart=$BIN_DIR/xuone-server -config $CONF_ONE/kcp.yaml
Restart=always
RestartSec=3
LimitNOFILE=65535
User=root
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictNamespaces=true
LockPersonality=true
# AF_PACKET: 移植引擎的纯 Go Linux 抓包后端需要
RestrictAddressFamilies=AF_INET AF_INET6 AF_NETLINK AF_UNIX AF_PACKET
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

cat > "$UNIT_DIR/xu.service" <<EOF
[Unit]
Description=Xu QUIC tunnel server (UDP)
Documentation=https://github.com/$REPO_XU
After=network-online.target
Wants=network-online.target
ConditionPathExists=$CONF_XU/server.yaml

[Service]
ExecStart=$BIN_DIR/xu server -c $CONF_XU/server.yaml
Restart=on-failure
RestartSec=3
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=$CONF_XU
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
if [ "$NO_FIREWALL" = 0 ]; then
  systemctl enable --now xu-one-firewall >/dev/null 2>&1
fi
systemctl enable xu-one xu >/dev/null 2>&1
systemctl restart xu-one xu

# ---------- 本机防火墙放行（存在才动；云安全组需另行放行） ----------
if [ "$NO_FIREWALL" = 0 ]; then
  if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
    ufw allow "$XUONE_PORT/tcp" comment "xu-one FakeTCP" >/dev/null && info "ufw 放行 TCP $XUONE_PORT"
    ufw allow "$XU_PORT/udp" comment "xu QUIC" >/dev/null && info "ufw 放行 UDP $XU_PORT"
  fi
  if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state 2>/dev/null | grep -q running; then
    firewall-cmd --permanent --add-port="$XUONE_PORT/tcp" >/dev/null
    firewall-cmd --permanent --add-port="$XU_PORT/udp" >/dev/null
    firewall-cmd --reload >/dev/null
    info "firewalld 放行 TCP $XUONE_PORT / UDP $XU_PORT"
  fi
  if command -v nft >/dev/null 2>&1 && nft list ruleset 2>/dev/null | grep -q "hook input"; then
    nft add rule inet filter input tcp dport "$XUONE_PORT" accept 2>/dev/null || true
    nft add rule inet filter input udp dport "$XU_PORT" accept 2>/dev/null || true
  fi
fi

# ---------- 验证 ----------
sleep 2
systemctl is-active --quiet xu-one || { journalctl -u xu-one -n 30 --no-pager || true; die "xu-one 启动失败"; }
systemctl is-active --quiet xu || { journalctl -u xu -n 30 --no-pager || true; die "xu 启动失败"; }
info "两个服务均已 active"
ss -ulnp 2>/dev/null | grep -q ":$XU_PORT" || warn "UDP $XU_PORT 检测异常，请查看 journalctl -u xu"

# ---------- 客户端配置包 ----------
PSK_ONE="$(sed -n 's/^psk: *"\(.*\)"$/\1/p' "$CONF_ONE/kcp.yaml" | head -1)"
PSK_XU="$(sed -n 's/^psk: *"\(.*\)"$/\1/p' "$CONF_XU/server.yaml" | head -1)"
if [ -z "$XU_ADDR" ]; then
  V6="$(fetch_text https://api64.ipify.org 2>/dev/null || true)"
  V4="$(fetch_text https://api.ipify.org 2>/dev/null || true)"
  case "$V6" in *:*) XU_ADDR="[$V6]" ;; *) XU_ADDR="${V4:-SERVER_IP}" ;; esac
fi

mkdir -p "$BUNDLE_DIR"
chmod 0700 "$BUNDLE_DIR"
umask 077
cat > "$BUNDLE_DIR/kcp.yaml" <<EOF
# Xu-One TCP 客户端配置 -> 放到 C:\Program Files\XuOne-2\kcp.yaml
mode: client
psk: "$PSK_ONE"
cipher: aes-128-gcm
server_addr: "$XU_ADDR:$XUONE_PORT"
verify_checksum: true
keepalive_interval: 20s
session_timeout: 90s
conn_num: 1
stripe_conns: auto
tls:
  enabled: true
  sni: "www.microsoft.com"
  alpn: ["h2", "http/1.1"]
  fingerprint: chrome
kcp:
  mode: brutal
  mtu: 1350
  sndwnd: 4096
  rcvwnd: 4096
  data_shards: 0
  parity_shards: 0
  auto_fec: false
  bandwidth_mbps: $XUONE_MBPS
  max_bandwidth_mbps: $XUONE_MBPS
  auto_tune: true
  brutal_max_loss: 0.50
  brutal_burst_kb: 48
socks5:
  listen: "127.0.0.1:1081"
EOF

cat > "$BUNDLE_DIR/xu-client.yaml" <<EOF
# Xu UDP 客户端配置 -> 放到 C:\Program Files\XuOne-2\xu-client.yaml
server: "$XU_ADDR:$XU_PORT"
psk: "$PSK_XU"
sni: "xu"
insecure: true
socks5: "127.0.0.1:10808"
auth_window: 30
cc: $XU_CC
up_mbps: 0
transport: $XU_CLIENT_TRANSPORT
EOF

cat > "$BUNDLE_DIR/README.txt" <<EOF
Windows 客户端一键安装/升级:
1. 新建文件夹, 放入 onekey-windows.bat (仓库 scripts/onekey-windows.bat)
2. 在同目录建 client-configs\ 子文件夹, 放入本目录的 kcp.yaml 与 xu-client.yaml
3. 双击 onekey-windows.bat (自动请求管理员权限)
   - TCP 客户端需要 Npcap (https://npcap.com/#download)
   - UDP 客户端零驱动依赖
4. FlClash 里添加两个 SOCKS5 节点: 127.0.0.1:1081 (TCP) / 127.0.0.1:10808 (UDP)
   多台服务器: 第二台起用 onekey-windows.bat -Node <名字> 安装（见脚本内说明）

服务器管理:
  systemctl status xu-one xu
  journalctl -u xu-one -u xu -f
  bash install-server.sh status | bundle | uninstall
EOF
chmod 0600 "$BUNDLE_DIR"/*.yaml

cat <<EOF

$(echo -e "${GREEN}================ Xu-One 双协议服务端安装完成 ================${PLAIN}")
Xu-One TCP : [::]:$XUONE_PORT  (FakeTCP+KCP brutal ${XUONE_MBPS}Mbps auto_tune, TLS 伪装)
Xu     UDP : [::]:$XU_PORT  (QUIC cc=$XU_CC, 服务端 transport=$XU_TRANSPORT, 客户端 transport=$XU_CLIENT_TRANSPORT)
客户端地址 : $XU_ADDR
服务       : xu-one.service / xu.service  (均 active, 开机自启)

--- 客户端配置 1/2: Xu-One TCP (kcp.yaml, SOCKS5 127.0.0.1:1081) ---
$(cat "$BUNDLE_DIR/kcp.yaml")

--- 客户端配置 2/2: Xu UDP (xu-client.yaml, SOCKS5 127.0.0.1:10808) ---
$(cat "$BUNDLE_DIR/xu-client.yaml")

$(echo -e "${YELLOW}云安全组请放行: TCP $XUONE_PORT + UDP $XU_PORT${PLAIN}")
客户端配置包: $BUNDLE_DIR (含 PSK, 权限 600, 请勿外传)
重新打印: bash install-server.sh bundle
卸载:     bash install-server.sh uninstall [--purge]
$(echo -e "${GREEN}=============================================================${PLAIN}")
EOF
