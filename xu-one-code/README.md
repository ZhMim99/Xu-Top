# Xu-One

> **v0.7.3 版本说明**：UDP 自适应续调（高 RTT 不再锯齿、上限 30MB/s、udpfec 包 1400）；一键脚本默认 `cc: rate`，`onekey-windows.bat -Node <name>` 支持追加第二台服务器节点并自动写入 FlClash。详见 `docs/releases/v0.7.3.md`。
>
> **v0.7.2 版本说明**：UDP（xu）新增自研自适应定速拥塞控制 `cc: rate`（`down_mbps: 0` / `up_mbps: 0`），UDP 吞吐追平 TCP 并可自适应不同线路；FEC 冗余降到 ~1.15×，新增 `xu fec[dbg]` 诊断；详见 `docs/releases/v0.7.2.md`。
>
> **v0.7.1 版本说明**：修复 UDP（udpfec）卡死（cwnd 失控 / 流控窗口泄漏 / 坏通道回退），xu 更新为 0.7.3-xuone.1，详见 `docs/releases/v0.7.1.md`。
>
> **v0.7.0 版本说明**：v0.7.0 在 v0.6.1 的 TCP 主链路（移植 kcp-over-tcp v1.6.1）基础上，合并了自研 UDP 项目 [Xu](https://github.com/ZhMim99/Xu) v0.7.2，形成 TCP + UDP 双协议（详见下方"双协议一键安装"）；TCP 引擎参数与 v0.6.1 相同。
>
> **v0.6.1 版本说明**：Xu-One 的数据面已直接移植自 [kcp-over-tcp](https://github.com/filefox/kcp-over-tcp) v1.6.1（AGPL-3.0，详见 `THIRD_PARTY_NOTICES.md` 与 `LICENSE`），以解决此前 v0.4/v0.5 FakeTCP+KCP 路径的实际体感慢、重传高的问题。当前核心链路为：**本机 SOCKS5 → smux v2 连接池 → KCP brutal（kcp-over-tcp fork）→ TLS 1.3 伪装 + AEAD → 有状态 FakeTCP（Linux AF_PACKET / Windows Npcap）→ 服务端 → 目标站点**。
>
> - 新客户端 `xuone-client v0.7.0` 使用 **Npcap**（运行时需要 `wpcap.dll`）；旧版 WinDivert 说明仅对 `v0.4.x` 及更早的 legacy 二进制有效。
> - 新配置为 YAML：`C:\Program Files\XuOne-2\kcp.yaml`（客户端）与 `/etc/xu-one/kcp.yaml`（服务端）。旧的 `config.json`、`xuone-keygen`、证书 pin/双向 TLS 仅属于历史版本；`v0.6.x` 使用双方共享的 PSK + TLS 1.3 camouflage。
> - 当前生产参数（`v0.6.1` 起沿用至 `v0.7.0`，依据实测重传/速度选择）：`kcp.mode=brutal`、`mtu=1350`、`sndwnd=4096`、`rcvwnd=4096`、`bandwidth_mbps=300`、`max_bandwidth_mbps=300`、**`auto_tune=true`**、`auto_fec=false`、`data_shards=0/parity_shards=0`、`cipher=aes-128-gcm`、`tls.enabled=true`、`stripe_conns=auto`。
>   - 实测：固定 300 Mbps（`auto_tune=false`）单流约 25.8 MB/s，但重传约 13.7%；开启 `auto_tune=true` 后约 **25.1 MB/s**、重传约 **4.8%**（20 秒 AWS 本机回环源测试，5 秒统计区间峰值）。实测明细见 `HANDOFF.md`。
> - Windows 客户端后台运行时将日志写入 `C:\ProgramData\XuOne\logs\client.log`（超过 10 MB 自动轮转 `.1`），可用 `XUONE_LOG_FILE` 覆盖路径；防火墙抑制规则名使用独立的 `xuone-in` / `xuone-out`，不会覆盖 kcp-over-tcp 的规则。
> - 下面的协议、目录和命令章节保留为历史 v0.4/v0.5 自研实现文档，**不是** v0.6.x 的当前数据面说明；当前移植代码位于 `internal/kco/`、`internal/kcoapp/` 与 `internal/kco/kcpgo/`，配置模板见 `scripts/kcp-server.example.yaml` 与 `scripts/kcp-client.example.yaml`。

## 双协议一键安装（Xu-One TCP + Xu UDP，2026-12-24 合并）

本仓库已合并作者自己的 UDP 项目 [Xu](https://github.com/ZhMim99/Xu) v0.7.2（MIT 自有代码，位于 `xu/` 嵌套 Go 模块，独立编译为 `xu` 二进制；二进制因链接 GPL 依赖整体为 GPL-3.0+，与仓库 AGPL-3.0 兼容，详见 `THIRD_PARTY_NOTICES.md`）。两条数据面**互相独立、并行运行**：

| 通道 | 引擎 | 本地 SOCKS5 | 服务端端口 | 运行依赖 |
|---|---|---|---|---|
| Xu-One TCP | FakeTCP + KCP brutal + TLS 伪装（移植 kcp-over-tcp v1.6.1） | `127.0.0.1:1081` | TCP 4000 | 服务端 root/AF_PACKET + RST 抑制；客户端 Npcap |
| Xu UDP | QUIC + 自适应拥塞控制（cc=auto, transport=auto） | `127.0.0.1:10808` | UDP 4433 | 零特权、零驱动 |

### 全新服务器一键安装（两个协议 + 两份配置）

```bash
# root 运行；默认 TCP 4000 + UDP 4433，自动生成两份独立 PSK 配置
bash <(curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/install-server.sh)
# 离线/未发布 Release 时：
bash install-server.sh --binary-dir /path/to/binaries   # xuone-server-linux-<arch> + xu-linux-<arch>
bash install-server.sh --source /path/to/repo            # 从源码编译（自动装 Go）
```

- 生成 `/etc/xu-one/kcp.yaml`（TCP）与 `/etc/xu/server.yaml`（UDP），注册 `xu-one.service` / `xu.service` / `xu-one-firewall.service`（RST 抑制），开机自启。
- 客户端配置包输出在 `/etc/xu-one/client-bundle/`（`kcp.yaml` + `xu-client.yaml`，含 PSK，权限 600）；`install-server.sh bundle` 可重新打印。
- 升级：重跑同一命令，保留现有 PSK/端口/配置；旧二进制自动备份 `.bak.<时间戳>`。
- **云安全组需放行 TCP 4000 + UDP 4433**（脚本只处理本机防火墙）。
- 子命令：`status` / `bundle` / `uninstall [--purge]`。

### Windows 一键安装/升级（bat）

双击 `scripts/onekey-windows.bat`（自动提权）：

1. 优先使用 bat 同目录或 `update\` 下的本地安装包（`xuone-client*.exe`、`xu-windows-amd64.zip`），否则自动下载两个仓库的最新 Release（Xu 包带 SHA256 校验）。
2. 把服务器生成的两份配置放进 `client-configs\` 子目录即自动安装；旧文件先备份到 `C:\Program Files\XuOne-2\backup\<时间戳>\`。
3. TCP 走既有计划任务 `XuOneClient2`（SYSTEM、开机自启）；UDP 新建 `XuOneUdpClient`（SYSTEM、开机自启、崩溃 1 分钟自动重启），日志 `C:\ProgramData\XuOne\logs\xu-client.log`（启动时 >10 MB 轮转）。
4. 生成 FlClash 节点片段 `xu-one-clash-nodes.yaml`（1081/10808 两个 SOCKS5 节点），**不会改动 FlClash 本身**；TCP 需要 Npcap，缺失时提示下载但不影响 UDP。
5. 参数：`-DryRun`（只打印计划）、`-LocalOnly`（不联网）、`-NoSmoke`（跳过烟测）。

> 旧 v0.4 安装脚本（config.json + 证书流程）已备份到 `scripts/legacy/`，不再适用于 v0.6.x。

旧版（v0.4.x 及更早）：本机 SOCKS5 → smux 多路复用 → TLS 1.3（双向证书 pin）→ KCP（stream 模式）→ FakeTCP（伪装 TCP 的原始套接字 / WinDivert）→ 服务端 → 目标站点。

- 服务端：Debian 11 x86_64（systemd + iptables/ip6tables），支持 IPv4 与 IPv6 双栈监听，raw `ip6:tcp` / `ip4:tcp` 套接字。
- 客户端：Windows 10/11 x64（WinDivert 2.2.2），也可以直接在 FlClash 中作为本地 SOCKS5 节点使用（`xu-one-clash.yaml` 已随安装器生成）。
- 依赖库：`github.com/xtaci/kcp-go/v5 v5.6.70`、`github.com/xtaci/smux v1.5.63`、`golang.org/x/crypto v0.47.0`（`chacha20poly1305` XChaCha20-Poly1305）、Go 标准库 `crypto/tls` / `crypto/hkdf` / `crypto/hmac`；Go 1.24.x。**没有自创任何加密算法**：KCP 层用 XChaCha20-Poly1305 AEAD（`kcp.NewAEADCrypt`）+ 预共享密钥（PSK）派生的双向独立密钥；应用层用 Go 标准库 TLS 1.3（ECDSA P-256 自签证书 + SHA-256 证书 pin + 双向 client/server 证书校验）；SYN 预认证用标准库 HMAC-SHA256。

> 仅用于你拥有或获得授权的网络与设备。FakeTCP 会发送真实 TCP 报文；服务端需要 root（raw socket），客户端需要管理员（WinDivert）。

---

## 1. 目录结构

```
Xu-One/
├── .github/workflows/release.yml     # tag v* 触发：交叉编译 + 打包 WinDivert + 发布 Release
├── cmd/
│   ├── xuone-server/main.go          # 服务端（Linux）
│   ├── xuone-client/main.go          # 客户端（Windows / Linux）
│   ├── xuone-keygen/main.go          # 生成证书、服务端 config.json、客户端 bundle
│   ├── fakeserver/main.go            # 阶段 1 调试工具：FakeTCP echo 服务端
│   └── fakeclient/main.go            # 阶段 1 调试工具：FakeTCP echo 客户端
├── internal/
│   ├── faketcp/                      # 伪装 TCP 的传输层（序号/ACK/窗口/重传/keepalive）
│   │   ├── segment.go                # TCP 段构造/解析、IPv4/IPv6 校验和、options
│   │   ├── conn.go                   # 连接状态机、监听器、PacketConn（net.Conn 兼容）
│   │   ├── transport_linux.go        # Linux raw ip4:tcp / ip6:tcp 套接字（服务端）
│   │   ├── transport_windows.go      # Windows WinDivert 2.2 收发（客户端）
│   │   ├── segment_test.go           # 纯单测
│   │   ├── pacer_test.go             # 匀速发包（pacing）单测
│   │   ├── replay.go / replay_test.go        # 有限窗口重放缓存及其单测
│   │   ├── flood_test.go             # SYN 洪水/垃圾载荷/半开淘汰/重置/重放单测
│   │   └── loopback_linux_test.go    # 回环集成测试（需要 CAP_NET_RAW）
│   └── tunnel/
│       ├── config.go                 # 配置结构（含 FEC/窗口/限速/PSK）、bundle 编解码
│       ├── crypt.go                  # PSK → HKDF → 方向密钥 XChaCha20-Poly1305、PayloadVerifier、SYN HMAC 预认证
│       ├── slots.go                  # 服务端会话名额（优先淘汰未认证会话）
│       ├── stats.go                  # KCP 全局计数器快照（重传/丢包/FEC 恢复/bad_crypto）+ 运行统计
│       ├── certs.go                  # 证书生成、pin、双向 TLS 配置
│       ├── proto.go                  # 目标地址请求编码、双向转发
│       ├── server.go                 # 服务端：KCP → TLS → smux → 拨号目标（SSRF 防护）
│       ├── client.go                 # 客户端：SOCKS5 → smux → TLS → KCP → FakeTCP
│       ├── config_test.go            # 配置归一化 / FEC 校验 / 限速换算 / PSK 校验单测
│       ├── crypt_test.go             # 方向密钥/反射/错误 PSK/篡改/SYN 预认证单测
│       ├── slots_test.go             # 会话名额淘汰单测
│       ├── tunnel_test.go            # 纯单测（bundle / 请求编码 / mTLS 双向 pin）
│       ├── v03_linux_test.go         # Linux 回环：洪泛中合法连接、服务端重启自动恢复、错误 PSK
│       ├── bench_linux_test.go       # 吞吐基准（XU_BENCH_MB 门控）
│       └── loopback_linux_test.go    # 端到端回环测试（IPv4 + IPv6，需要 CAP_NET_RAW）
├── scripts/
│   ├── install-server.sh             # 服务端一键安装 / 卸载 / 打印 bundle
│   ├── install-client.ps1            # Windows 一键安装 / 卸载（管理员 PowerShell，UTF-8 with BOM）
│   ├── README-client.txt             # 打包进 Windows zip 的使用说明
│   └── xuone-clash.yaml              # FlClash / Mihomo 配置模板
├── go.mod / go.sum
├── LICENSE                           # AGPL-3.0（v0.6.0-port1 起整体分发许可；移植自 kcp-over-tcp）
├── LICENSE-Xu-One-MIT                # 历史自写部分的原始 MIT 许可声明
├── THIRD_PARTY_NOTICES.md            # kcp-over-tcp / kcp-go / 其它依赖归属与修改说明
└── README.md
```

---

## 2. 协议与安全模型（第一版）

| 层 | 内容 |
|---|---|
| 传输 | FakeTCP：真实 TCP 报文（SYN/SYN-ACK/ACK/PSH/ACK/FIN、选项 MSS=1440/SACK/时间戳/窗口缩放），由原始套接字（Linux）或 WinDivert（Windows）直接收发；内核 TCP 栈不参与 |
| 可靠性 | KCP（`kcp-go v5.6.70`，stream 模式，MTU 1200，NoDelay(1,20,2,1)，**发送窗口 1024 / 接收窗口 4096**（可分别配置，默认见 §8.4），**FEC 10 数据 + 3 校验**） |
| KCP 加密 / 防重放 | **v0.3.0 起**：预共享密钥 `psk`（base64 的 32 字节随机数，两端一致）经 HKDF-SHA256 派生两把方向密钥（`client-to-server` / `server-to-client` 的 info 不同），用 `kcp.NewAEADCrypt` 的 XChaCha20-Poly1305（24 字节随机 nonce/包，16 字节 tag）；两端各自 Seal=出方向、Open=入方向，反射回发送端的包解不开。FakeTCP 层另有**有限窗口**的重复包缓存（最近 8192 个载荷的 SHA-256 前 16 字节，仅内存、重启丢失，只是缓解，不是安全边界） |
| 握手状态管理 | **v0.3.0 起**：SYN 的 ISN 带无状态预认证（低 16 位 = 截断 HMAC-SHA256(synKey, 30s 时间窗 ‖ 高 16 位随机数)），校验失败不分配状态、不回包；peer 只有收到通过 AEAD 校验的载荷才转 `established`；半开超时 6s（FIFO，名额满时先淘汰最老的半开 peer，已建立的不淘汰），established 空闲 60s 清理；会话名额满时优先关闭未完成认证（10s 内未完成 TLS 握手）的会话 |
| 认证 + 加密 | TLS 1.3（`MinVersion=TLS1.3`），双方各持一张自签 ECDSA P-256 证书（10 年）；服务端 `RequireAnyClientCert` + 校验客户端证书 SHA-256 pin；客户端 `InsecureSkipVerify` + `VerifyPeerCertificate` 校验服务端证书 SHA-256 pin（pin 即信任锚，来自 `xuone-keygen`） |
| 多路复用 | `smux v1.5.63`，协议版本 2（支持半关闭 `CloseWrite`），KeepAlive 10s / 超时 30s，MaxFrameSize 32768，**MaxReceiveBuffer 16MB，MaxStreamBuffer 8MB**（v0.4.0 起） |
| 抗突发 | FakeTCP `inboxSize` 8192 个报文；可选 `tx_rate_kbps` 在 FakeTCP 实际发送段上按客户端共享令牌桶匀速限速（含 FEC/重传），默认 0=不限；自适应 FEC `auto_fec` 默认开启（低丢包剪枝到 0/3）；每 5 秒打印一次 KCP 重传/丢包/FEC 恢复与 `rx_dropped` |
| 本地代理 | SOCKS5 无用户名密码（仅监听 `127.0.0.1:1080`），仅 CONNECT（TCP），不支持 UDP ASSOCIATE |
| 服务端出口 | 服务端直接 `net.Dial` 目标，拒绝回环/私网/链路本地/组播/CGNAT/保留地址（SSRF 防护） |

**已知限制（第一版）：**

- 不支持 UDP（浏览器 QUIC/HTTP3 会回退到 TCP；FlClash 配置里 `udp: false`）。
- SOCKS5 本机端口无认证，任何本机进程都能用它——这是本地代理的常规做法，但同一台机器的其他用户/恶意软件可以用它上网。
- 服务端是**单机直出**，没有流量混淆/域名前置/抗 DPI 的额外层：ISP 若主动识别"没有三次握手却有数据的 TCP 流"可能阻断；这正是阶段 0 基准要观察的现象。
- 证书 10 年有效，轮换用 `install-server.sh --rotate-keys`（会重新生成 bundle，客户端需重新安装）。
- `internal/faketcp` 用序列号/窗口模拟 TCP 状态机，但不做拥塞控制（KCP 自己管节奏）。

---

## 3. 依赖与版本

| 组件 | 版本 | 说明 |
|---|---|---|
| Go | 1.24.x（go.mod `go 1.24.0`） | 本机验证用 Go 1.24.3 |
| `github.com/xtaci/kcp-go/v5` | v5.6.70 | 要求 go >= 1.24.0 |
| `github.com/xtaci/smux` | v1.5.63 | 要求 go >= 1.24.0 |
| `golang.org/x/crypto` | v0.47.0 | 仅用 `chacha20poly1305`（XChaCha20-Poly1305）；HKDF/HMAC 用 Go 1.24 标准库 |
| WinDivert | 2.2.2-A（x64） | LGPLv3，原样随 Windows 客户端 zip 分发，附 `LICENSE-WinDivert.txt` |

Go 模块代理：国内环境可 `go env -w GOPROXY=https://goproxy.cn,direct`。

---

## 4. 编译

### Windows（PowerShell，普通权限即可编译）

```powershell
cd Xu-One
$env:GOTOOLCHAIN='local'      # 避免自动下载其它 Go 工具链
go build ./...
go test ./internal/tunnel -run 'TestBundleRoundTrip|TestRequestRoundTrip|TestTLSMutualPinning' -v
# 本地编译 Windows 客户端（需要自行把 WinDivert.dll / WinDivert64.sys 放同目录）
go build -trimpath -ldflags "-s -w -X main.version=dev" -o dist\xuone-client.exe .\cmd\xuone-client
```

### Debian（root 或普通用户均可编译）

```bash
cd Xu-One
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=dev" -o dist/xuone-server-linux-amd64 ./cmd/xuone-server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=dev" -o dist/xuone-keygen-linux-amd64 ./cmd/xuone-keygen
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=dev" -o dist/xuone-server-linux-arm64 ./cmd/xuone-server
```

### 回环集成测试（Linux，需要 CAP_NET_RAW，可用用户命名空间代替 root）

```bash
# Debian/Ubuntu，普通用户：unshare 创建独立网络命名空间 + root 映射
unshare -Urn sh -c 'ip link set lo up; go test ./internal/faketcp/ ./internal/tunnel/ -v -count=1 -timeout 240s'
```

预期输出（已实测，Linux 6.6，Go 1.24.3）：

```
=== RUN   TestLoopbackEcho                 ... --- PASS
=== RUN   TestTunnelLoopbackIPv4           ... --- PASS
=== RUN   TestTunnelLoopbackIPv6           ... --- PASS
ok  	github.com/ZhMim99/Xu-One/internal/faketcp	5.186s
ok  	github.com/ZhMim99/Xu-One/internal/tunnel	15.686s
```

---

## 5. 发布（GitHub Actions）

- 推送 `v*` 标签触发 `.github/workflows/release.yml`：Linux amd64/arm64 构建 `xuone-server` / `xuone-keygen` / `xuone-client`，Windows amd64 构建 `xuone-client.exe` 并与 WinDivert 2.2.2 打成 `XuOne-client-windows-amd64.zip`，全部挂到 GitHub Release。
- Release 资产名固定：
  - `xuone-server-linux-amd64`、`xuone-server-linux-arm64`
  - `xuone-keygen-linux-amd64`、`xuone-keygen-linux-arm64`
  - `xuone-client-linux-amd64`、`xuone-client-linux-arm64`
  - `XuOne-client-windows-amd64.zip`（内含 `xuone-client.exe`、`WinDivert.dll`、`WinDivert64.sys`、`LICENSE`、`LICENSE-WinDivert.txt`、`xu-one-clash.yaml`、`README-client.txt`）
- 手动触发：Actions → release → Run workflow（产物只存 artifact，不发布 Release）。

---

## 6. 服务端一键安装（Debian，root）

### 6.1 在线安装（服务器可访问 github.com）

```bash
# Debian，root
curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/install-server.sh -o /tmp/install-server.sh
bash /tmp/install-server.sh --listen <SERVER_IPV6> --port 4000
```

不传 `--listen` 时自动挑选第一个全局单播地址（优先 IPv6）。首次安装会：安装二进制到 `/usr/local/bin`，在 `/etc/xu-one/` 生成证书/配置/bundle，注册 `xu-one-firewall.service`（iptables/ip6tables 丢弃内核在 4000 端口发出的 RST）与 `xu-one.service`，并打印 Windows 一键安装命令。

**最简一键（自动选最新版 + 自动探测监听 IP）：**

```bash
# Debian，root（或 sudo）
curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/onekey-server.sh -o /tmp/onekey-server.sh
sudo bash /tmp/onekey-server.sh                 # 等价于 latest + 自动 listen，其余参数透传
# 或直接：curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/onekey-server.sh | sudo bash
```

脚本会下载并执行 `install-server.sh`，完成后打印 BUNDLE 和 Windows `onekey-windows.bat` 的使用提示；`--bundle` 只重印 BUNDLE，`--uninstall [--purge]` 卸载。所有 `install-server.sh` 参数（`--listen`、`--port`、`--binary-dir`、`--no-firewall`、`--rotate-keys`）都可直接透传。

### 6.2 离线安装（服务器只能 IPv6 / GitHub 不可达时）

```powershell
# Windows PowerShell：交叉编译并 scp 到服务器（root 密码登录）
$env:GOTOOLCHAIN='local'; $env:GOOS='linux'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
cd Xu-One
New-Item -ItemType Directory -Force dist | Out-Null
go build -trimpath -ldflags "-s -w" -o dist\xuone-server-linux-amd64 .\cmd\xuone-server
go build -trimpath -ldflags "-s -w" -o dist\xuone-keygen-linux-amd64 .\cmd\xuone-keygen
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
scp dist\xuone-server-linux-amd64 dist\xuone-keygen-linux-amd64 scripts\install-server.sh "root@[<SERVER_IPV6>]:/tmp/"
```

```bash
# Debian，root
mkdir -p /tmp/xu-bin && mv /tmp/xuone-server-linux-amd64 /tmp/xu-bin/xuone-server-linux-amd64 && mv /tmp/xuone-keygen-linux-amd64 /tmp/xu-bin/xuone-keygen-linux-amd64
bash /tmp/install-server.sh --binary-dir /tmp/xu-bin --listen <SERVER_IPV6> --port 4000
```

### 6.3 安装后检查（Debian，root）

```bash
systemctl status xu-one --no-pager          # active (running)
journalctl -u xu-one -n 20 --no-pager       # 应看到 listening on [2407:...]:4000
ip6tables -S OUTPUT | grep 4000             # 应有 --sport 4000 --tcp-flags RST,RST -j DROP
cat /etc/xu-one/client-bundle.txt           # Windows 安装用 bundle（敏感，等同客户端私钥）
```

> raw 套接字不会出现在 `ss -ltn` 里，这是正常现象（阶段 1 已验证）。
> 云厂商安全组/防火墙需放行 **TCP 4000**（以及 UDP 4000，方便以后切换）入站。

### 6.4 服务端撤销 / 卸载

```bash
# Debian，root
bash /tmp/install-server.sh --uninstall            # 停服务、删 unit、删规则、删二进制；保留 /etc/xu-one
bash /tmp/install-server.sh --uninstall --purge    # 连同 /etc/xu-one（私钥、配置、bundle）一起删
/etc/xu-one/firewall.sh down                       # 只撤销防火墙规则
# 等价手工撤销：iptables -D OUTPUT -p tcp --sport 4000 --tcp-flags RST RST -j DROP ; ip6tables -D OUTPUT -p tcp --sport 4000 --tcp-flags RST RST -j DROP
```

---

## 7. Windows 客户端一键安装（管理员 PowerShell）

**最简一键 bat（推荐）：** 下载 `onekey-windows.bat`（`https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/onekey-windows.bat`，右键另存为），把服务器输出的 BUNDLE 复制到剪贴板（或把 `bundle.txt` 放在 bat 同目录，或运行后粘贴），双击运行（自动请求管理员权限）。它会自动下载 `onekey-windows.ps1` + `install-client.ps1` 并完成主节点安装；若本机已有指向另一台服务器的主节点，会询问是否作为附加节点（1081/1082…）通过 `add-node.ps1` 安装，并更新 FlClash 配置。

**一键升级到最新 Release：** 双击 `upgrade-windows.bat`（`https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/upgrade-windows.bat`，自动请求管理员权限）。不需要 BUNDLE，保留现有 `config.json`/PSK/证书；升级主节点并遍历 `C:\Program Files\XuOne\nodes.json` 中的所有附加节点（替换 exe + WinDivert、重启计划任务、`-check`），同时把旧 exe 备份为 `xuone-client.prev.exe`，重建包含全部节点的 `xu-one-clash.yaml`，最后经每个本地 SOCKS 端口测试 204。可传 `-Version v0.3.0` 指定版本。附加节点列表双写：`XuOne\nodes.json` + 每个节点目录的 `node.json`；升级时还会扫描 `C:\Program Files\XuOne-*` 目录和升级前的旧 `xu-one-clash.yaml`（按监听端口反查进程/计划任务），即使 `nodes.json` 丢失也会自动找回并写回，不再丢节点。

```powershell
# Windows，管理员 PowerShell
irm https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/install-client.ps1 -OutFile $env:TEMP\install-client.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File $env:TEMP\install-client.ps1 -Bundle "<服务器安装脚本打印的 BUNDLE=... 后面的字符串>"
```

安装器做的事：

1. 从 GitHub Release 下载 `XuOne-client-windows-amd64.zip`，解压到 `C:\Program Files\XuOne`（含 `xuone-client.exe`、`WinDivert.dll`、`WinDivert64.sys`）。
2. `-Bundle` base64url 解码写入 `config.json`，并 `icacls` 收紧为仅 SYSTEM/Administrators 可读（内含客户端私钥）。
3. 生成 `C:\Program Files\XuOne\xu-one-clash.yaml`（FlClash/Mihomo 配置：`socks5 127.0.0.1:1080, udp: false`，规则 `MATCH,Proxy`）。
4. 为服务器 IP 添加**持久化**直连路由（`netsh interface ipv6|ipv4 add route ... store=persistent`，下一跳取默认路由的网关，IPv6 `/128` 或 IPv4 `/32`，metric 1），防止 FlClash TUN 把隧道流量再抓回去。注意不能把 `/128` 写成 on-link（`::`）——若服务器不在同一二层链路会直接断网（实测踩过）。
5. `Register-ScheduledTask -TaskName XuOneClient -Trigger AtStartup -Principal SYSTEM(Highest)` 注册开机自启任务并立即启动。
6. 运行 `xuone-client.exe -check` 做一次 FakeTCP 握手 + TLS 1.3 + smux 检查。

> `install-client.ps1` 带中文提示，文件必须保存为 **UTF-8 with BOM**（Windows PowerShell 5.1 对无 BOM 的 UTF-8 脚本按 ANSI 解码会报语法错误）。修改脚本后请确认 BOM 仍在。

常用参数：`-Version v0.1.0` 指定版本；`-SourceDir .\XuOne-client-windows-amd64` 用本地解压目录代替下载；`-NoRoute` 不添加路由；`-NoStart` 只安装不启动；`-SkipCheck` 跳过检查；`-Uninstall` 卸载（加 `-Purge` 同时删安装目录）。

卸载（Windows，管理员 PowerShell）：

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File install-client.ps1 -Uninstall           # 删计划任务 + 路由
powershell -NoProfile -ExecutionPolicy Bypass -File install-client.ps1 -Uninstall -Purge   # 另删 C:\Program Files\XuOne
```

### 7.1 FlClash 用法

1. FlClash → **配置（Profiles）→ 添加/导入 → 从本地文件导入** → 选 `C:\Program Files\XuOne\xu-one-clash.yaml` → 启用。
2. 节点组 **Proxy** 选 **Xu-One**（或 DIRECT 直连）。
3. 打开"系统代理"或"TUN 模式"均可：TUN 模式下服务器地址已有 `/128` 直连路由，不会被 TUN 捕获造成回环。
4. 不要为这个节点开启 UDP（SOCKS5 无 UDP ASSOCIATE，QUIC 会失败，浏览器自动回退 TCP）。

### 7.2 Windows 手动运行 / 排查（管理员）

```powershell
& "C:\Program Files\XuOne\xuone-client.exe" -check -config "C:\Program Files\XuOne\config.json"   # 握手检查
& "C:\Program Files\XuOne\xuone-client.exe" -config "C:\Program Files\XuOne\config.json"          # 前台常驻
curl.exe -x socks5h://127.0.0.1:1080 -m 15 https://api.ipify.org -w "`nHTTP %{http_code}`n"       # 经代理访问
schtasks /Query /TN XuOneClient /V /FO LIST                                                       # 查看任务状态
schtasks /End /TN XuOneClient ; schtasks /Run /TN XuOneClient                                     # 重启任务
Get-NetRoute -AddressFamily IPv6 -DestinationPrefix "<server>/128"                                # 查看直连路由
Remove-NetRoute -AddressFamily IPv6 -DestinationPrefix "<server>/128" -Confirm:$false             # 撤销活动直连路由
netsh interface ipv6 delete route prefix=<server>/128 interface=<ifIndex> store=persistent        # 撤销持久化直连路由
```

### 7.3 多节点（另一台服务器 + 本地增加节点）

每个节点 = 一台独立服务器（各自有自己的证书/PSK/bundle）+ 本机一个独立的 `xuone-client` 实例（各自监听不同的 `127.0.0.1:<port>`）。

1. 在第二台服务器上安装（Debian，root）：
   ```bash
   # 在线（能访问 github.com）
   curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/install-server.sh -o install-server.sh
   bash install-server.sh --version v0.3.0 --listen <第二台服务器公网IP> --port 4000
   # 或离线：把 release 的 xuone-server-linux-amd64 / xuone-keygen-linux-amd64 传到服务器某目录后
   # bash install-server.sh --version v0.3.0 --binary-dir /path/to/dir --listen <IP> --port 4000
   bash install-server.sh --bundle   # 重新打印这台服务器的客户端 bundle
   ```
   安全组 / 云防火墙需放行该服务器的 TCP **和** UDP 4000 端口（脚本会在本机 iptables/ip6tables 放行，云侧需自己放行；`--no-firewall` 可跳过本机规则）。
2. 在已装好主客户端的 Windows 上（管理员 PowerShell）添加节点：
   ```powershell
   # add-node.ps1 随 release zip 一起发布，也可从仓库下载
   irm https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/add-node.ps1 -OutFile $env:TEMP\add-node.ps1
   powershell -NoProfile -ExecutionPolicy Bypass -File $env:TEMP\add-node.ps1 `
     -Bundle "<第二台服务器的 BUNDLE>" -Name "Xu-One-2" -SocksPort 1081 `
     -InstallDir "C:\Program Files\XuOne-2" -TaskName "XuOneClient2"
   ```
   脚本会：从主安装目录复制客户端文件和 WinDivert 到新目录；写独立 `config.json`（`socks_listen=127.0.0.1:1081`）；为第二台服务器加持久 `/128` 或 `/32` 直连路由；注册独立开机任务；把节点登记到 `C:\Program Files\XuOne\nodes.json`；并重写 `C:\Program Files\XuOne\xu-one-clash.yaml`（`proxies` 里同时有 `Xu-One` 和 `Xu-One-2`，`Proxy` 组可选其一）；最后启动并 `-check`。
3. 回到 FlClash：重新导入/更新 `C:\Program Files\XuOne\xu-one-clash.yaml`（或在配置页重载），在 **Proxy** 组里切换 `Xu-One` / `Xu-One-2`。更多节点重复第 2 步（换 `-Name`、`-SocksPort` 如 1082、`-InstallDir`、`-TaskName` 如 `XuOneClient3`）。
4. 验证第二节点：`curl.exe -x socks5h://127.0.0.1:1081 -m 15 https://api.ipify.org`；如需手动重跑检查：`& "C:\Program Files\XuOne-2\xuone-client.exe" -check -config "C:\Program Files\XuOne-2\config.json"`。

删除某个附加节点（Windows，管理员 PowerShell）：
```powershell
schtasks /End /TN XuOneClient2 ; schtasks /Delete /TN XuOneClient2 /F
Remove-Item "C:\Program Files\XuOne-2" -Recurse -Force
# 编辑 C:\Program Files\XuOne\nodes.json 删掉对应项，再运行一次 add-node.ps1（或手动从 xu-one-clash.yaml 删掉该 proxy 与组内引用）
# 如确认不再用该服务器，撤销其直连路由：
netsh interface ipv6 delete route prefix=<第二台服务器IP>/128 interface=<ifIndex> store=persistent
netsh interface ipv4 delete route prefix=<第二台服务器IP>/32 interface=<ifIndex> store=persistent
```

---

## 8. 预期输出

服务端（`journalctl -u xu-one -f`）：

```
listening on [<SERVER_IPV6>]:4000 ...
session ... connected
stats ...
```

客户端 `-check`：打印 FakeTCP 握手 + TLS 1.3 + smux 建链耗时并以退出码 0 结束；失败时打印原因并以非 0 退出。

---

## 8.1 性能调优配置（两端 config.json）

服务端 `/etc/xu-one/config.json` 与客户端 `config.json`（或 keygen 打出的 bundle）新增以下字段，旧配置缺少这些字段时自动取默认值：

| 字段（json） | 默认 | 含义 |
|---|---|---|
| `fec_data` | `10` | KCP FEC 数据分片数；与 `fec_parity` 同时为 0 视为未设置 → 用默认值 |
| `fec_parity` | `3` | KCP FEC 校验分片数；设 0（且 `fec_data > 0`）显式关闭 FEC；`fec_data + fec_parity` 不能超过 256 |
| `kcp_window` | `4096` | 兼容旧配置的合并窗口（报文数）；当 `kcp_send_window` / `kcp_recv_window` 未写时作为回退值（若 `kcp_window` 就是默认 4096，发送窗口回退到新的默认 1024） |
| `kcp_send_window` | `1024` | **发送窗口**（报文数，16..65535），限制发送端未确认在途数据量，从而限制关闭旧流后排在 KCP 有序字节流里的残留数据。v0.3.2 新增 |
| `kcp_recv_window` | `4096` | **接收窗口**（报文数，16..65535），接收端通告窗口，覆盖高 BDP 链路。v0.3.2 新增 |
| `tx_rate_kbps` | `0` | 该端发送方向的匀速限速（kbit/s，0=不限）。换算：`bytes/s = tx_rate_kbps * 1000 / 8`，并按 KCP 头/AEAD/FEC 线损系数折算到应用层写入。看视频卡顿时优先在**服务端**设置（下行是瓶颈），建议设为实际线路带宽的 ~80%；客户端设置则限制上行了 |

> ⚠ **两端 `fec_data` / `fec_parity` 必须一致**（kcp-go 不做 FEC 协商，不一致会解不开包）。`kcp_window` 两端可以不同，但建议一致。`tx_rate_kbps` 是各端独立的本端发送限速。

`xuone-keygen` 对应参数：`-fec-data 10 -fec-parity 3 -kcp-window 4096 -kcp-send-window 1024 -kcp-recv-window 4096 -tx-rate-kbps 0`（写入服务端 config.json 与客户端 bundle；客户端 bundle 的 `tx_rate_kbps` 固定 0，客户端如需限速手工改 client config.json）。

限速实现（v0.3.1 起）：限速点在 **KCP 之上**（`internal/tunnel/pacer.go` 的 `pacedConn`，包在 KCP session 与 TLS 之间），而不是 FakeTCP `WriteTo`。原因：在 `WriteTo` sleep 会阻塞 kcp-go 的 post-processing goroutine，导致 `chPostProcessing`（容量 2048）填满后 kcp-go 静默丢段并触发重传风暴。放在 KCP 之前后，smux/TLS 写入被匀速切成小批，KCP 每次只 flush 小窗口，不再把瓶颈队列一次性灌满。`faketcp.PacketConn.SetSendRate` 仍保留为非阻塞队列实现（单测覆盖），但隧道不再调用它。

每 5 秒统计日志：

```
# 服务端 journalctl -u xu-one
stats peers=1 rx_seg=... tx_seg=... rx_bytes=... tx_bytes=... rx_dropped=0 rst=0 tx_err=0 sessions=1/64 | kcp retrans=... lost=... fec_recovered=... fec_errs=... in_seg=... out_seg=...
# 客户端
kcp stats retrans=... lost=... fec_recovered=... fec_errs=... rx_dropped=... in_seg=... out_seg=... srtt_ms=... rto_ms=... connected=true
```

说明：`kcp-go` 的计数器在进程内是**全局**的（`kcp.DefaultSnmp`，所有会话共享，无 per-session 接口）；`retrans`=KCP 重传报文数，`lost`=被判定丢失的报文数，`fec_recovered`=靠 FEC 恢复无需重传的报文数，`rx_dropped`=FakeTCP 收包队列满而本地丢弃的报文数（`inboxSize=8192`）。注意这些是自进程启动以来的累计值，观察 5 秒日志的**增量**。

---

## 8.2 v0.3.0：稳定与安全（只做稳定与安全，不加新功能）

### 配置新增字段 `psk`（破坏性变更，两端必须同时升级）

```json
"psk": "<base64(32 字节随机数)>"
```

- `xuone-keygen` 不带 `-psk` 时：若 `<dir>/config.json` 已有合法 `psk` 则沿用（改 FEC/窗口等参数重跑不会踢掉旧客户端），否则自动生成一个写入服务端 config.json 与 `client-bundle.txt`；也可用 `-psk '<base64 32字节>'` 指定。bundle 里已包含 `psk`，升级后需把新 bundle 重新交给 Windows 客户端（`install-client.ps1 -Bundle ...`）。
- 缺少或不合法的 `psk` 时两端启动即报错 `config: psk is empty` / `config: psk must decode to 32 bytes`，不会以明文 KCP 运行。
- `install-server.sh` 检测到旧 config 没有 `psk` 字段会自动重跑 keygen（保留证书、生成新 psk 和新 bundle）并重启服务；`install-client.ps1` 要求 bundle / 已有 config 带 `psk`。

### 7 条设计要点

1. **先认证再 established**：服务端 `faketcp` peer 默认半开；只有收到非空载荷且 `VerifyPayload`（用入方向密钥 Open XChaCha20-Poly1305 成功）才转 established 并移出半开队列。垃圾载荷/空 ACK 不改 `lastSeen`，peer 保持 6s 半开超时并优先被淘汰。
2. **无状态 SYN 预认证**：`ISN = nonce(16bit) << 16 | tag(16bit)`，`tag = BE16(HMAC-SHA256(synKey, "xu-one syn-hmac-sha256 v1" || BE32(floor(unix/30)) || BE16(nonce))[:2])`，`synKey = HKDF-SHA256(psk, "xu-one syn-hmac-sha256 v1")`。失败只累加 `syn_auth_fail`，不建 peer、不回包、不占名额。
   - 误通过概率：单次盲猜 `2^-16 ≈ 1.5e-5`；即使通过了也只能得到 6s 半开 peer（满了先被淘汰），没有 PSK 就无法发出能通过 AEAD 的载荷，**永远不能 established**。
   - 时钟偏差容忍：窗口 30s，服务端接受 `w-1, w, w+1` 三个窗口，两端时钟差 ≤ ±30s 均可（单个 token 在生成后约 60–90s 内有效）。
   - 旁路观察者重放：抓到合法 SYN 在有效窗口内重放会被接受 → 分配一个半开 peer 并向源地址回一个 SYN|ACK（轻微放大），不能建立会话、不能解密任何数据；若命中已建立的同一四元组则按第 4 点重置为新半开（详见下）。
3. **方向密钥**：HKDF 用不同 info 派生 `c2s` / `s2c` 两把 32 字节密钥；`directionalAEAD` 包装后传给 `kcp.NewAEADCrypt`（客户端 Seal=c2s/Open=s2c，服务端反之），把服务端的包反射回服务端（或反之）会解密失败，不会形成反射环路。AEAD 失败在 kcp-go 里计入 `DefaultSnmp.InCsumErrors`，日志显示为 `bad_crypto`。
4. **已建立 peer 收到新 ISN 的合法 SYN**：立即重置为新半开状态（新 iss、`rcvNxt=seq+1`、`createdAt=now`、移到 FIFO 尾）并回 SYN|ACK——客户端重启复用源端口时不会卡住；FakeTCP 载荷投递不校验序号一致性，所以旧 KCP 会话不受影响。未通过预认证的 SYN、以及半开状态下的重传 SYN（相同 ISN）都不改任何时间戳，**不会续期**。
   - 残余限制（如实说明）：客户端重启并复用源端口时，服务端 kcp-go `Listener` 内旧会话仍按 `remote addr` 存在且 conv 不匹配会丢弃新包，直到旧会话 smux keepalive 超时（30s）；客户端 TLS 握手超时 10s 后会自动换随机源端口重试（配合 2s 重试间隔，一般 ~12–22s 内恢复；源端口范围 10000 个，碰撞概率约 1/10000）。
5. **重放缓存只是有限窗口的缓解**：记录最近 8192 个入站载荷的 SHA-256 前 16 字节，仅在内存、单 goroutine 使用、重启清空；更早的载荷被淘汰后不再检出（KCP 自身序号去重和 TLS 1.3 记录层仍会丢弃重复明文）。它依赖 AEAD 每包随机 nonce 使合法密文永不重复。
6. **测试**：`faketcp/flood_test.go`（伪造 SYN 洪水零状态零回包、SYN+垃圾载荷不能 established、半开淘汰与扫除、重传 SYN 不续期、已建立 peer 被新合法 SYN 重置且旧载荷可再建立、满员全 established 时拒绝新 SYN、重放丢弃）、`faketcp/replay_test.go`、`tunnel/crypt_test.go`（方向密钥/反射/错误 PSK/篡改/PayloadVerifier/SYN 预认证）、`tunnel/slots_test.go`（优先淘汰未认证会话）、`tunnel/v03_linux_test.go`（真实 raw socket 洪泛期间合法客户端能连上、服务端重启后客户端自动恢复、错误 PSK 无法建链且 `syn_auth_fail>0`）。
7. **netem 吞吐对比**（真机或带 `sch_netem` 的内核；本轮云主机内核无 netem 模块，实际只在 `unshare -Urn` 里用 iptables statistic 做了 0% / 5% / 10% 丢包对比，如实记录在 §11）：

```bash
# Debian，root；在独立网络命名空间里做，避免影响真实流量
unshare -Urn sh -c '
  ip link set lo up
  tc qdisc add dev lo root netem limit 20000 delay 100ms 10ms loss 5%
  XU_BENCH_MB=16 XU_BENCH_RUNS=3 go test ./internal/tunnel -run TestThroughputBench -v -count=1 -timeout 900s
'
# 撤销：tc qdisc del dev lo root    （或直接退出命名空间）
# 10% 丢包把 loss 5% 改成 loss 10%；无延迟档位去掉 delay 参数
```

### 超时与统计

- 半开 FakeTCP peer 超时 6s；已建立 peer 空闲 60s 清理；KCP 会话未完成 TLS 1.3 握手 10s 超时（客户端握手超时同为 10s）；连接名额满时先关闭最老的未认证会话（等待其释放 <=1s），全部已认证才拒绝新会话。
- 客户端活性看门狗：TLS 握手完成后，若连续 35s 收不到服务端任何字节（smux 两端每 10s 互发 keepalive NOP，正常链路不会触发），主动断开并重连，使服务端重启后的恢复时间从 smux 默认的 ~60s 缩短到 ~35–40s。
- 两端每 5 秒日志新增字段：
  - 服务端：`rx_replay`、`rx_bad_auth`、`syn_ok`、`syn_evicted`、`syn_rejected`、`syn_auth_fail`、`bad_crypto`、`goroutines`、`heap_mb`（仍含 `rx_dropped`、`retrans/lost/fec_recovered/fec_errs`、`sessions=use/max`）。
  - 客户端：`rx_replay`、`rx_bad_auth`、`bad_crypto`、`goroutines`、`heap_mb`（仍含 `rx_dropped`、`retrans/lost/fec_recovered/fec_errs/srtt_ms/rto_ms`）。

### 长时间运行观测（本轮不做 pprof）

```bash
# Debian，root
journalctl -u xu-one -f | grep --line-buffered 'stats '          # 看 goroutines / heap_mb / sessions / peers / bad_crypto 趋势
systemctl status xu-one --no-pager                              # Memory 行
pid=$(systemctl show -p MainPID --value xu-one); grep -E 'VmRSS|Threads' /proc/$pid/status
ps -o pid,rss,vsz,etime,nlwp -p $pid                            # RSS/虚拟内存/运行时长/线程数
ls /proc/$pid/fd | wc -l                                        # fd 数（稳定不增长）
ip -6 neigh show | wc -l                                        # 邻居表规模
```

```powershell
# Windows，管理员 PowerShell
Get-Process xuone-client | Select-Object Id,WS,PM,Handles,CPU,StartTime   # 工作集/句柄/CPU
Get-Counter '\Process(xuone-client)\Thread Count'                        # 线程数
Get-NetTCPConnection -OwningProcess (Get-Process xuone-client).Id        # 本机连接数
```

判断标准：持续跑数小时后 `goroutines`、`heap_mb`、`sessions`、fd 数应围绕基线小幅波动而不是单调上涨；客户端日志里 `goroutines` 应稳定（每 SOCKS5 连接/流一个 goroutine，流关闭后回收）。

---

## 8.3 v0.3.1：seek 卡死修复（已由 v0.3.2 调整）

v0.3.1 把 smux 默认缓冲降到 `MaxStreamBuffer=256KB`、`MaxReceiveBuffer=4MB`，并把 `tx_rate_kbps` 限速移到 KCP 之上的 `pacedConn`。这解决了 4Mbps/5% 丢包下拖动进度条卡死 15s 的问题，但在低延迟高带宽（AWS）线路上大缓冲被收得太小，明显变慢。v0.3.2 恢复大缓冲并改为用 KCP 发送窗口上限控制残留积压。

## 8.4 v0.3.2：恢复大 smux 缓冲 + KCP 收发窗口分离

### 改动

1. **smux 缓冲恢复**：`MaxStreamBuffer=2MB`、`MaxReceiveBuffer=16MB`（与 v0.3.0 相同）。
2. **KCP 发送/接收窗口分离配置**：新增 `kcp_send_window`（默认 **1024**）与 `kcp_recv_window`（默认 **4096**）；`configureKCP` 调用 `SetWindowSize(send, recv)`。旧配置只写 `kcp_window` 时仍兼容：若为默认 4096，发送窗口自动取新的 1024；若显式设置为其他值（如 512/8192），两端窗口都回退到该值。`xuone-keygen` 新增 `-kcp-send-window`、`-kcp-recv-window`。
3. **思路**：smux 仍保留 2MB/16MB 的大接收窗口以跑满高 BDP 链路；但 smux 跑在 KCP 单一有序字节流上，服务端写满一个发送窗口（1024 段 ≈ 1.2MB）后 `kcp-go` 的 `WriteBuffers` 阻塞，进而阻塞 TLS/smux 写入。这样关闭旧视频流后，排在 KCP 流里位于新流 ReplyOK 之前的数据被限制在一个发送窗口量级，而不是旧的约 8MB。实测发送窗口 1536 在 20Mbps/200ms/5% 档位 seek 会退化到 3.67s，故默认 1024；512 在 100Mbps/50ms 档位吞吐掉到约 51Mbps，故不选。
4. **不采用**：没有改 KCP `NoDelay`（仍为 `1,20,2,1`），没有启用 `nc=0` 拥塞控制（此前实测 5% 丢包下吞吐崩到 30–45KB/s）。

### 测试（`stall_linux_test.go` + `throughput_linux_test.go`）

- `TestBulkDownloadSeekNewConnection`：4 条并发下载流打满 8s → 全部关闭模拟拖动进度条 → 立即新建 SOCKS5 连接，断言 **<3s** 成功（v0.3.2 已把阈值从 5s 收紧到 3s）。
- `TestThroughputDownload`（新增，不是旧 bench 的 256KB 信用限速版）：服务端目标无限速写，客户端通过 SOCKS5 持续读 N 秒，按 `bytes * 8 / elapsed` 统计单流下行吞吐；用于同条件对比不同版本。

在 AWS 服务器（Debian 13，kernel 6.12，2 vCPU）独立 `unshare -n` netns 中，仅对 FakeTCP 端口施加 netem（`prio` + `u32` 过滤，`limit 100000`）：

```bash
# Debian，root；FakeTCP 测试端口 34131（seek）/ 34121（吞吐）
unshare -n sh -c '
  ip link set lo up
  tc qdisc add dev lo root handle 1: prio bands 3
  tc qdisc add dev lo parent 1:3 handle 30: netem limit 100000 delay 25ms loss 0.1% rate 100mbit
  tc filter add dev lo parent 1: protocol ip prio 1 u32 match ip dport 34121 0xffff flowid 1:3
  tc filter add dev lo parent 1: protocol ip prio 2 u32 match ip sport 34121 0xffff flowid 1:3
  # 20Mbps/RTT200/5%：delay 100ms loss 5% rate 20mbit limit 50000
  cd /tmp/xu-repro
  XU_TP_SECONDS=6 XU_TP_RUNS=3 XU_TP_WARMUP=1 ./tunnel.test -test.run TestThroughputDownload -test.v
  XU_STALL_SATURATE_MS=8000 XU_STALL_PAUSE_MS=4000 ./tunnel.test -test.run TestBulkDownloadSeekNewConnection -test.v
'
# 撤销：退出 netns 自动清除；同一 netns 内撤销用 tc qdisc del dev lo root
```

实测（2026-12-23，AWS MY V6，3 次中位数；v0.3.0 与 v0.3.2 用同一份测试代码、同一 netem 条件）：

| 档位 | v0.3.0 吞吐中位数 | v0.3.2 吞吐中位数 | 比例 | v0.3.2 seek 新连接 |
|---|---|---|---|---|
| RTT 50ms / 丢包 0.1% / 100Mbps | 55.64 Mbps | 59.14 Mbps | 106.3% | **176ms** |
| RTT 200ms / 丢包 5% / 20Mbps | 9.07 Mbps | 8.45 Mbps | 93.2% | **913ms** |

- 验收线：吞吐 ≥ v0.3.0 的 90%（两档分别 ≥50.08 / ≥8.16 Mbps）且大流量拖动后新连接 <3s；两档同时通过。
- 说明：20Mbps/5% 丢包档位本身波动较大（v0.3.0 三次 6.92–9.64 Mbps，v0.3.2 三次 8.35–10.04 Mbps；多次混合运行中 v0.3.2 整体不低于 v0.3.0）。未在真实 AWS 公网浏览器/YouTube 上实测。

## 8.5 v0.3.3：客户端会话池 + 连续拖动 + 卡死根因修复

- 客户端会话池默认 4（`session_pool`，范围 1–8），每个会话独立 FakeTCP 连接；新流选积压最少健康会话，无进展会话停分配并重建。
- 修复真实 AWS 连续大流量下载卡死：FakeTCP raw `sendto` 瞬时 `ENOBUFS/EAGAIN` 不再冒泡成致命写错误，而是短暂重试后按丢包处理；服务端写 smux 流失败时关闭整个会话，避免客户端收到半帧永久阻塞；客户端流建立失败在 3 个会话间重试（4s/次，总预算 15s）。
- 超时自动诊断：`watchSession` 12s 无进展时输出各会话 WaitSnd、SRTT、全局重传与 goroutine 堆栈（`%TEMP%\xu-one-diag.log` / 服务端日志）。
- 实测（AWS MY V6，真实公网，100MB `proof.ovh.net` 交替各 5 次中位数）：默认 1024 发送窗口 Xu-One 100.04Mbps vs filefox/kcp-over-tcp 129.69Mbps = **77.1%**；服务端与客户端配置 `"kcp_send_window": 1536` 时 **119.05 vs 120.3Mbps = 99.0%**。说明 1536 能让高 BDP 公网链路跑满，但在 100Mbps netem 队列上会因约 2MB 排队延迟触发 KCP 重传，吞吐仅约 44Mbps，因此默认仍取 1024；高带宽低延迟线路可按需把两端 `kcp_send_window` 调到 1536。
- netem 档位（AWS 隔离 netns，默认 1024，2026-12-23）：RTT 50ms/0.1%/100Mbps 约 58–60Mbps（v0.3.0 55.64，≥90%）；RTT 200ms/5%/20Mbps 中位约 10.5Mbps（v0.3.0 9.07，≥90%）。120 秒连续拖动（57 轮、285 条新连接）：0 失败，最大建立 197ms（<3s）。

## 8.6 v0.3.4：多会话并发窗口预算 & 断流修复

- 根因一：`sharedSendWindowSize` 原实现为 `base / (active * 2)`，4 个活跃会话时每个仅分到配置窗口的 1/8，总在途预算只有单会话的一半。已改为 `base / active`（下限 64），聚合在途预算等于单会话 `kcp_send_window`。
- 根因二：服务端写 smux 流遇到 `wn=0` 的正常关流（`io.ErrClosedPipe`，如浏览器取消视频流）也被当成致命错误并关闭整个 smux 会话，导致同会话其它下载被掐断（`curl (56)`）。现在只有部分写（`wn>0`）或非正常关流错误才关闭整个会话。
- 新增测试：`TestSharedSendWindowSize`、`TestRelayClosedStreamZeroWriteNotFatal`、`TestRelayPartialWriteIsFatal`、`TestConcurrentThroughputDownload`；新增 Windows 并发测速脚本 `scripts/bench-concurrent.ps1`。
- 实测（AWS MY V6，真实线路 Windows → AWS，`kcp_send_window=1536`，Vultr 新加坡 100MB，5 轮）：单流中位 156.94Mbps；4 并发中位 161.11Mbps（102.7%）；8 并发中位 163.03Mbps（103.9%）；5 轮 65 次下载 0 中断。测试期间 speed.cloudflare.com 持续 429，改用 Vultr 目标。
- netem（100Mbps/25ms/0.1%，默认 1024）：单流 55.6、4 并发 63.1（113.5%）、8 并发 70.9（127.4%），0 失败；120 秒连续拖动 54 轮 270 连接 0 失败，最大建立 361ms。安全回归与 Windows 全量测试通过。

## 8.7 v0.3.5：删除窗口平分，客户端级共享令牌桶 + 每会话待发队列上限

- 删除客户端/服务端按活跃会话数平分 `kcp_send_window` 的逻辑：空闲长连接不再占预算，每个会话始终使用配置的完整发送窗口。
- 删除旧 `internal/tunnel/pacer.go`（KCP 前每会话独立限速，统计不到 FEC/重传）；改为在 FakeTCP 实际发送段上计费：客户端池内所有会话共享一个 `RateLimiter`；服务端按客户端（IPv4 地址 / IPv6 /64）共享一个带引用计数的令牌桶（`SendLimiterFor`）。计费包含 KCP/AEAD/FEC 头和 IP/TCP 头，`tx_rate_kbps` 手动设置总速率，突发上限 5 ms。
- kcp-go v5.6.70 的 `UDPSession` 没有导出待发队列限制接口，`WriteBuffers` 只在写入前检查一次 `WaitSnd < snd_wnd`；新增 `boundedWriteConn` 把 TLS 写入切成 ≤ MSS 块（MTU 1200 → 1130B），使每会话 `WaitSnd` 精确不超过 `kcp_send_window`。
- 新测试：`TestRateLimiter*`、`TestBoundedWriteConnSplitsToMSS`、`TestClientRateLimitersSharePerClient`、`TestIdleStreamsDoNotSlowSingleDownload`、`TestSharedServerRateLimit`。
- 实测（AWS 隔离 netem，2026-12-23）：
  - 100mbit/100ms RTT/0.1% 丢包、sendwin 1536、3 会话挂 6 条空闲连接时单流中位 36.77 Mbps vs 无空闲 38.01 Mbps（96.7%，≥90% 通过）。
  - 100mbit/25ms/0.1%、sendwin 1024、3 轮：单流中位 43.04、4 并发 42.41（98.5%）、8 并发 61.70（143.3%），0 失败。
  - 120 秒连续拖动：49 轮、245 条新连接、0 失败，最大建立 847ms，平均 398ms。
  - 20 Mbps 手动限速（4 会话共享）：FakeTCP 载荷接收单流 18.13 Mbps / 4 并发 18.10 Mbps，未被放大到 4 倍；低速率下 KCP 会因限速队列产生部分伪重传，应用层有效吞吐约 8～10 Mbps，但线上总量受同一令牌桶约束。
- Windows `go vet ./...`、`go test ./...` 与 Linux 安全回归（TunnelLoopback IPv4/IPv6、FloodLegitClientConnects、ReconnectAfterServerRestart、WrongPSK）均通过。

## 8.8 v0.4.0：数据面重做（批量收发、共享 WinDivert、自适应 FEC、8 MiB smux）

完整说明、实测数字和未验证项见 Release 页面（源文件 `docs/releases/v0.4.0.md`）。摘要：Linux FakeTCP 改用 `sendmmsg`/`recvmmsg` 批量收发；Windows 客户端会话池共享一个 WinDivert 句柄；本地 MIT `kcp-go` 副本支持自适应 FEC 剪枝（`auto_fec` 默认开启，干净线路剪到 0/3 并跳过 RS 编码/parity 加密）；smux `MaxStreamBuffer` 提升到 8 MiB。AWS 干净回环吞吐从 v0.3.5 的约 150 Mbps 提升到约 210 Mbps（+39%）；真实 AWS/SGLite6 服务端 v0.4.0 线路结果待部署后实测，详见 Release 说明。

---

## 9. 常见错误排查

| 现象 | 可能原因 | 验证方法 | 处理 |
|---|---|---|---|
| 客户端 `-check` 超时：`faketcp: handshake ... timed out` | 云安全组/防火墙未放行 TCP 4000；`--listen` 填了服务器没有的地址 | 服务器 `journalctl -u xu-one` 看是否有收到 SYN 的日志；`ip6tables -L INPUT -n -v`；云控制台看安全组 | 放行 TCP 4000 入站；`--listen` 用服务器真实全局单播地址或留空自动探测 |
| `WinDivertOpen failed` / `The specified module could not be found` | 缺 `WinDivert.dll`/`WinDivert64.sys` 或不在 exe 同目录；不是管理员 | `dir "C:\Program Files\XuOne"` | 重跑安装器；用管理员 PowerShell |
| 客户端报 `load WinDivert.dll: ...` | 用了 WinDivert 2.0/2.1 的旧 DLL | 文件版本应为 2.2.2 | 用 Release zip 里自带的 DLL |
| `-check` 通过但浏览器打不开 | FlClash 没启用配置/没选 Xu-One 节点；系统代理没开；访问的是 IPv4-only 网站而服务器是 IPv6-only 出口 | `curl.exe -x socks5h://127.0.0.1:1080 -m 15 https://api.ipify.org`；服务器 `curl -4 -m 5 https://api.ipify.org` | 见 §10 "IPv6-only 服务器"；FlClash 里确认节点组 |
| 服务端日志 TLS handshake 失败 | 客户端 config.json 与服务器证书不匹配（重新跑过 `--rotate-keys` 但没重装客户端） | 对比服务器 pin（`/etc/xu-one/keygen.out`）与客户端连接日志 | 用新 bundle 重跑 `install-client.ps1 -Bundle ...` |
| 服务端日志 `blocked target` | 目标解析到私网/回环（SSRF 防护） | 看日志里目标地址 | 正常现象；测试内网目标需在测试代码里启用 `AllowLocalTargets` |
| `systemctl status xu-one` 失败，日志 `open raw ip6:tcp socket ... operation not permitted` | systemd 丢了 CAP_NET_RAW（改用了非 root 用户或自定义 CapabilityBoundingSet） | `journalctl -u xu-one -n 30` | 用脚本生成的 unit（root + NoNewPrivileges 不影响 root 的 CAP_NET_RAW） |
| 日志有大量 `RxRST` | 中途设备的 RST（被忽略，不影响）或服务器内核 RST 未被丢弃 | 服务器 `ip6tables -S OUTPUT \| grep 4000` | 确认 `xu-one-firewall.service` active；`/etc/xu-one/firewall.sh up` |
| 开了 FlClash TUN 就断 | TUN 把去服务器的包抓回代理，形成环路 | `Get-NetRoute -AddressFamily IPv6 -DestinationPrefix "<server>/128"` | 重跑 `install-client.ps1 -Bundle ...`（会补路由），或手动 `New-NetRoute` |
| 页面部分资源失败 / 视频卡 | 服务器是 IPv6-only，纯 IPv4 的站点/节点不可达 | 服务器 `curl -4 -m 5 https://www.google.com` 返回 000 | 见 §10 |
| `certificate pin mismatch` | 中间人、连到别的服务器、或 bundle 过期 | 对比 `/etc/xu-one/keygen.out` 中的 pin | 重新分发 bundle |
| 启动报 `config: psk is empty` / `psk must decode to 32 bytes` | 旧版（v0.2.0）config 没有 `psk`，或手改坏了 | 看 `config.json` 是否有 `psk` | 服务端重跑 `xuone-keygen -dir /etc/xu-one ...`（自动生成 psk）或 `install-server.sh`；客户端用新 bundle 重跑 `install-client.ps1 -Bundle ...` |
| 客户端一直 `handshake ... timed out`，服务端日志 `syn_auth_fail` 快速增长 | 两端 `psk` 不一致（只升级了一端 / 客户端仍用旧 config），或两端时钟差超过 30s | 对比两端 `psk` 前几个字符；对时 `timedatectl` | 两端使用同一 psk / 新 bundle；同步时钟（NTP） |
| 日志 `bad_crypto` 持续增长但无正常流量 | 老版本客户端（无 AEAD 的包）或有人在探测；或 psk 不一致（但预认证已先挡掉） | 确认所有客户端已升级 | 全部升级到 v0.3.0；`bad_crypto` 只是计数，不影响正常会话 |
| 日志 `rx_replay` 增长 | 重复密文被有限窗口重放缓存丢弃（正常应为 0；增长说明有重放或链路重复投递） | 观察是否持续增长 | 持续增长时考虑更换 `psk` |

---

## 10. 重要说明：IPv6-only 服务器 + 宿主机 DNS64/NAT64

当前部署的服务器（SGLite6）**只有 IPv6 全局地址、没有 IPv4 默认路由**（`curl -4` 返回 000）。但它的上级网络提供了 **DNS64 + NAT64**：只有 A 记录的域名会被解析成 `2407:d840:20:1:...` 的合成 IPv6 地址并由 NAT64 出口访问 IPv4 互联网。

实测（经隧道）：`api.ipify.org`（仅 A 记录）→ 200，出口 IP `103.190.178.253`；`www.baidu.com` → 200；Google/Cloudflare/GitHub → 200。

限制：直接写 IPv4 字面量的目标（无 DNS 参与）在服务端没有 IPv4 路由，会失败；UDP 未支持。

---

## 11. 已验证 / 未验证清单

**已验证（实际运行过，2026-12-23）：**

- Windows x64 + Go 1.24.3：`go build ./...`、`go vet ./...`（windows/amd64 与 linux/amd64）通过。
- `internal/tunnel` 纯单测（bundle 编解码、目标地址编码、mTLS 双向 pin 含错误 pin 拒绝）在 Windows 通过。
- Linux 6.6 命名空间内（`unshare -Urn`，Go 1.24.3）：`internal/faketcp` 回环 echo 测试（IPv4）通过；`internal/tunnel` 的 SOCKS5 → FakeTCP（127.0.0.1 与 ::1）→ KCP → TLS 1.3 → smux → 目标 echo 端到端测试通过（IPv4 与 IPv6 均通过）。
- GitHub Actions `release` 工作流：v0.1.0 构建成功并发布 7 个 Release 资产（linux amd64/arm64 × server/keygen/client + `XuOne-client-windows-amd64.zip`）。
- 服务端 SGLite6（Debian 11 x86_64，kernel 5.10.0-11-cloud-amd64，IPv6-only + DNS64/NAT64）：`install-server.sh --binary-dir` 安装成功；`xu-one.service` / `xu-one-firewall.service` active；journal 显示 `listening on [<SERVER_IPV6>]:4000`、`session [...] up`；ip6tables/iptables OUTPUT RST-drop 规则生效。
- Windows 11 x64 真机（管理员，经公网 IPv6）：`xuone-client.exe -check` 通过（FakeTCP 握手 + TLS 1.3 双向 pin + smux，约 0.7–0.9s）；`install-client.ps1` 从 GitHub Release 一键安装成功（计划任务 `XuOneClient` SYSTEM 运行、`xu-one-clash.yaml` 生成、`/128` 持久化路由经默认网关）；经 `socks5h://127.0.0.1:1080`：google generate_204 = 204、api64.ipify.org 显示服务器 IPv6、api.ipify.org（IPv4-only，DNS64）= 200 / 103.190.178.253、cloudflare/github/baidu = 200；`-Uninstall` 能干净移除任务、进程、活动与持久路由。
- **WinDivert 路径**：IPv6 过滤器/发包/收包/校验和已在真机实测通过。IPv4 路径（`ip and tcp and ip.SrcAddr == ...`）仍未在 Windows 真机实测。

**v0.3.0 已验证（2026-12-23 实际运行）：**

- Windows x64 + Go 1.24.3：`go build ./...`、`go vet ./...` 通过；`internal/faketcp` 与 `internal/tunnel` 纯单测（PSK 必填、XChaCha20-Poly1305 双向独立密钥解密交叉验证、payload verifier、SYN-HMAC 窗口 ±30s、sessionSlots 淘汰逻辑）通过。
- Linux 6.6 命名空间内（`unshare -Urn`，Go 1.24.3）：`go test ./internal/faketcp/ ./internal/tunnel/ -count=1` 全通过，含 `TestFloodForgedSynStateless`、`TestSynThenGarbageNoEstablish`、`TestFloodWhileLegitConnects`、`TestFullEstablishedRejectsNewSyn`、`TestRetransmittedSynDoesNotExtendHalfOpen`、`TestEstablishedPeerResetOnNewSyn`、`TestReplayFromEstablishedDropped`、`TestSweepIdleEstablished`、`TestTunnelFloodLegitClientConnects`、`TestTunnelWrongPSK`、`TestTunnelReconnectAfterServerRestart`（实测 37.5s 恢复，测试 deadline 50s）。
- 吞吐对比（Linux 6.6 命名空间，loopback + `iptables -A INPUT -p tcp --dport 34120 -m statistic --mode random --probability P -j DROP`，16 MiB × 3 次 / 轮，单流 bench）：

  | 丢包率 | v0.2.0 中位数 MB/s | v0.3.0 中位数 MB/s | 说明 |
  |---|---|---|---|
  | 0% | ≈19.8 | ≈21.2 | 在噪声范围内 |
  | 5% | ≈19.0 | ≈19.0 | 持平 |
  | 10% | ≈16.8 | ≈14.3 | 约 -15%，CPU 时间反而更低，vm 单核噪声大，未定位到确定机制 |

  说明：vm 内核无 `sch_netem` 模块，无法运行 README §8.2 的延迟档位；以上为 1 vCPU loopback 数字，只用于改动前后同条件对比，不代表真实线路带宽。另：在 loopback 上对 OUTPUT 链 DROP 会让 `sendto` 返回 `EPERM`（内核把本地发出的包被 OUTPUT 丢弃报告给发送方），导致 KCP 写入失败连接卡死——这是测试手段的假象，不是代码缺陷；丢包模拟必须放在 INPUT 链（或真实 netem/真实线路）。
- 公网 IPv6 两端升级到 v0.3.0 后的端到端验证见 §12 阶段 5 记录。

**v0.3.2 已验证（2026-12-23，AWS MY V6 Debian 13 kernel 6.12 实际运行）：**

- Windows x64 Go 1.24.3：`go build ./...`、`go test ./...` 通过（含新增 `TestKCPSplitWindows`）。
- AWS 独立 netns 内完整 Linux tunnel 测试套件全部通过（含 `TestBulkDownloadSeekNewConnection` 无 netem 3.16s、IPv4/IPv6、洪水、错误 PSK、服务端重启重连）。
- netem 两档吞吐 + seek 对比见 §8.4：100Mbps/50ms/0.1% 为 59.14Mbps vs v0.3.0 55.64Mbps（106.3%），seek 176ms；20Mbps/200ms/5% 为 8.45Mbps vs 9.07Mbps（93.2%），seek 913ms；均满足 ≥90% 吞吐且 seek <3s。
- 发送窗口 1536 实测在 20Mbps/200ms/5% 档位 seek 3.67s（失败），512 在 100Mbps 档位吞吐约 51Mbps（余量不足），确认默认 1024。

**未验证 / 需要你确认：**

- Windows 客户端 IPv4 服务器路径（当前部署的服务器是 IPv6，未覆盖）。
- FlClash 导入 `xu-one-clash.yaml` 后系统代理 / TUN 模式下的实际浏览体验（配置已生成并通过 YAML 校验，未在 FlClash 内实际加载）。
- 吞吐 / 延迟 / 长时间稳定性与运营商 QoS 表现（阶段 0 基准尚未回传）。
- 服务器重启后服务与防火墙规则是否自动恢复（由 systemd enable 保证，未实际 reboot 验证）。

---

## 12. 开发阶段记录

> 每个版本的完整更新说明在 GitHub Releases 页面（源文件 `docs/releases/<tag>.md`，打 tag 时由 `.github/workflows/release.yml` 自动写入 Release 正文和下方 Full Changelog 链接），本文件只做开发阶段速览。

- 阶段 1：FakeTCP 传输层（Linux raw socket 服务端 + Windows WinDivert 客户端 + 回环测试）。
- 阶段 2+3：KCP + smux + TLS 1.3 双向 pin + SOCKS5 本机代理 + 服务端 SSRF 防护（本仓库当前状态）。
- 阶段 4（已做一部分）：性能调优——KCP FEC（默认 10/3，两端可配）、KCP 窗口 4096、smux 缓冲 16MB/2MB、FakeTCP inbox 8192、5 秒 KCP/FakeTCP 统计、FakeTCP 发送匀速限速（`tx_rate_kbps`）。
- 阶段 5（v0.3.0）：只做稳定与安全——握手状态管理（SYN 预认证、先 AEAD 认证再 established、6s/10s/60s 超时、名额满先淘汰未认证）、KCP 层 PSK XChaCha20-Poly1305 双向独立密钥、有限窗口重放缓存、补充洪水/错误密钥/重放/重启恢复测试、长跑观测日志字段。回退：服务器保留 `xuone-server.v0.2.0.bak` + `config.json.v0.2.0.bak`，客户端保留 `xuone-client.v0.2.0.exe` 与 `client-v020.zip`（v0.2.0 无 psk，回退需同时回退两端）。
- 阶段 5 部署验证（2026-12-23，公网 IPv6，两端同时升级到 v0.3.0）：服务器先备份 `/usr/local/bin/xuone-{server,keygen}.v0.2.0.bak`、`/etc/xu-one/{config.json,client-bundle.txt}.v0.2.0.bak`；`xuone-keygen` 自动生成新 `psk` 并写入 config.json 与 client-bundle.txt；Windows 用 `install-client.ps1 -Version v0.3.0 -Bundle <新 bundle>` 覆盖安装，`-check` 715ms 通过；经 `socks5h://127.0.0.1:1080` google generate_204 = 204（1.1s）、api.ipify/api64.ipify = 200；`systemctl restart xu-one` 后客户端约 37.5s 自动恢复（新会话 `session [...] up`，统计日志出现 `rx_replay/rx_bad_auth/syn_* /sessions=use/max/bad_crypto/goroutines/heap_mb` 字段）。GitHub Release v0.3.0 已发布 7 个资产，v0.2.0 Release 保留可回退。