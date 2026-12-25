#!/usr/bin/env bash
# Xu-One server one-key installer (Debian/Ubuntu, run as root).
#
#   bash onekey-server.sh                                  # install latest release, auto-detect listen IP
#   bash onekey-server.sh --listen 1.2.3.4 --port 4000     # any install-server.sh flag is passed through
#   bash onekey-server.sh --binary-dir /root/xuone-bin     # offline binaries directory
#   bash onekey-server.sh --bundle                         # just print the client bundle again
#   bash onekey-server.sh --uninstall [--purge]            # remove service / rules / binaries
#   curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/onekey-server.sh | sudo bash
#
# It downloads scripts/install-server.sh from the repository (or uses the copy
# next to this script), runs it, and prints the Windows one-click .bat hint.
set -euo pipefail

REPO="ZhMim99/Xu-One"
BRANCH="${XUONE_BRANCH:-main}"
BASE_URL="https://raw.githubusercontent.com/${REPO}/${BRANCH}/scripts"

log() { printf '[xu-one-onekey] %s\n' "$*"; }
die() { printf '[xu-one-onekey] ERROR: %s\n' "$*" >&2; exit 1; }

# --- root ------------------------------------------------------------------
if [ "$(id -u)" -ne 0 ]; then
  self="${BASH_SOURCE[0]:-}"
  if [ -n "$self" ] && [ -f "$self" ] && command -v sudo >/dev/null 2>&1; then
    log "not root, re-running with sudo ..."
    exec sudo bash "$self" "$@"
  fi
  die "must be run as root (use: sudo bash $0 ...)"
fi

# --- locate install-server.sh ---------------------------------------------
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

INSTALLER=""
if [ -n "${XUONE_INSTALL_SERVER_SH:-}" ] && [ -f "${XUONE_INSTALL_SERVER_SH}" ]; then
  INSTALLER="${XUONE_INSTALL_SERVER_SH}"
else
  self="${BASH_SOURCE[0]:-}"
  if [ -n "$self" ] && [ -f "$self" ] && [ -f "$(dirname "$self")/install-server.sh" ]; then
    INSTALLER="$(dirname "$self")/install-server.sh"
  fi
fi

if [ -z "$INSTALLER" ]; then
  command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1 || die "curl or wget is required"
  INSTALLER="$WORK/install-server.sh"
  url="${BASE_URL}/install-server.sh?ts=$(date +%s)"
  api="https://api.github.com/repos/${REPO}/contents/scripts/install-server.sh?ref=${BRANCH}&ts=$(date +%s)"
  log "downloading scripts/install-server.sh"
  if command -v curl >/dev/null 2>&1; then
    # GitHub API raw first: raw.githubusercontent.com can be stale for a few
    # minutes right after a push; fall back to raw CDN if the API is rate-limited.
    if curl -fsSL --retry 2 --connect-timeout 20 -H "Accept: application/vnd.github.raw" -H "Cache-Control: no-cache" -o "$INSTALLER" "$api" 2>/dev/null && head -n 1 "$INSTALLER" | grep -q '^#!'; then
      :
    else
      curl -fsSL --retry 3 --connect-timeout 20 -o "$INSTALLER" "$url" || die "download failed: $url"
    fi
  else
    wget -q -O "$INSTALLER" "$url" || die "download failed: $url"
  fi
fi

# --- check if user only wants the bundle / uninstall ------------------------
ONLY_BUNDLE=0
for a in "$@"; do
  [ "$a" = "--bundle" ] && ONLY_BUNDLE=1
done

log "running $(basename "$INSTALLER") $*"
set +e
bash "$INSTALLER" "$@"
RC=$?
set -e
[ "$RC" -eq 0 ] || die "install-server.sh failed with exit code $RC"

# --- Windows one-click bat hint --------------------------------------------
if [ "$ONLY_BUNDLE" = 0 ] && [ -f /etc/xu-one/client-bundle.txt ]; then
  BUNDLE="$(cat /etc/xu-one/client-bundle.txt)"
  cat <<EOF

==================== Windows 本机一键安装（只需一次） ====================
1) 下载一键脚本到本机（任选其一）：
   https://raw.githubusercontent.com/${REPO}/${BRANCH}/scripts/onekey-windows.bat
   （浏览器打开后右键"另存为" -> onekey-windows.bat）
2) 复制下面这一整行 BUNDLE（或复制服务器上 /etc/xu-one/client-bundle.txt 的内容）：
${BUNDLE}
3) 右键 onekey-windows.bat -> 以管理员身份运行（或直接双击，会自动请求管理员权限）。
   脚本会自动读取剪贴板里的 BUNDLE（读不到会提示粘贴），下载最新客户端并完成安装：
   安装目录 C:\\Program Files\\XuOne、SOCKS5 127.0.0.1:1080、开机任务 XuOneClient、FlClash 配置。
   如果本机已装了指向另一台服务器的主节点，脚本会提示把它作为附加节点（1081/1082...）安装。

再次打印 BUNDLE：bash $0 --bundle
========================================================================
EOF
fi