# UDP（xu）性能改进交接说明 —— 给接手的 AI

> 背景：用户是 Xu-One 的作者，自用代理项目；两条数据面并行：**TCP 主链路**（移植的 kcp-over-tcp v1.6.1）与 **UDP 链路**（自研/合并的 Xu，QUIC + udpfec）。
> 用户说：**"还是 TCP 更快，我想改进 UDP"**。最终验收标准是 **用户真实体感的 YouTube 4K 观看/拖动**，测速数字只是参考。

## 0. 用户偏好 / 硬约束（必须遵守）

- 中文、简洁、直接；不输出任何 PSK / 密码 / token。
- 改任何东西前先备份；**改端口 / 防火墙 / 其它协议 / SGLite 之前必须先问用户**。
- 不擅自 push / 发 Release（push main 之前已获授权；新 Release 要先问）。
- 不要动 TCP 主链路（internal/kco、xuone-*），不要把旧的自研 FakeTCP/KCP 代码再引入主链路。
- FlClash 必须保持运行（用户要求）；SGLite 服务器是别人的生产机，别乱动。
- 每轮改动更新 `HANDOFF.md`（顶部是最新记录）与 `THIRD_PARTY_NOTICES.md`，并 commit + push main。

## 1. 仓库与部署

- 仓库：`E:\ai\Xu-one\Xu-One`（分支 `port-kcp-over-tcp`，remote `github` → https://github.com/ZhMim99/Xu-One.git，main 最新 `b6edd1b`）
- 许可：仓库整体 AGPL-3.0；原 Xu-One 自写代码 MIT 在 `LICENSE-Xu-One-MIT`；`THIRD_PARTY_NOTICES.md` 必须保留。
- 最新 Release：**v0.7.3**（v0.7.0/1/2/3 都在）。资产：`xu-linux-{amd64,arm64}.zip`、`xu-windows-amd64.zip`、`xuone-server-linux-*`、`xuone-client-windows-amd64.exe`、`XuOne-client-windows-amd64.zip`、`SHA256SUMS.txt`、LICENSE*、THIRD_PARTY_NOTICES.md。
- CI：`.github/workflows/release.yml`（tag `v*` 触发，构建+发布）。

### 两条数据面

| | TCP 主链路（参照物，不动） | UDP 链路（要改的） |
|---|---|---|
| 代码 | `internal/kco/`（kcp-over-tcp v1.6.1 移植）、`internal/kcoapp/`、`cmd/xuone-client`、`cmd/xuone-server` | 嵌套 Go 模块 `xu/`（上游 ZhMim99/Xu v0.7.2 + 大量 Xu-One 修改；版本串 `0.7.3-xuone.1`），`xu/cmd/xu` |
| 二进制 | xuone-server / xuone-client.exe | xu（server / client 子命令） |
| 服务端配置 | `/etc/xu-one/kcp.yaml` | `/etc/xu/server.yaml` |
| 客户端配置 | `C:\Program Files\XuOne-2\kcp.yaml` | `C:\Program Files\XuOne-2\xu-client.yaml` |
| 端口 | TCP 4000（AWS） | UDP 4433（AWS） |
| 本地 SOCKS5 | 127.0.0.1:1081 | 127.0.0.1:10808 |
| systemd | xu-one.service（+ xu-one-firewall.service 抑制 RST） | xu.service |

TCP 关键参数（v0.6.1 起定稿）：`mode=brutal, mtu=1350, sndwnd=rcvwnd=4096, bandwidth_mbps=300, max_bandwidth_mbps=300, auto_tune=true, auto_fec=false, cipher=aes-128-gcm, TLS 伪装开启, stripe_conns=auto, conn_num=1`。

### 服务器 / 本机

- **AWS（主）**：IPv6 `[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]`，SSH 端口 51557，root。`xu.service`(UDP 4433) + `xu-one.service`(TCP 4000)。
- **破云 brea.cloud**：`38.247.26.28`，SSH 31266，root（生产机，另有 caddy/sing-box/kcp-over-tcp 在跑，**别动**）。xu/xu-one 已用 install-server.sh 装好。
- **SGLite**：`2407:d840:21:114:514::60`。UDP 节点正常；**TCP 4000 超时未解决**（与 UDP 性能无关）。
- SSH 免交互凭据在 `%TEMP%\xu-ssh\`：`askpass-aws.cmd`、`askpass-brea.cmd`、`known_hosts_aws`、`known_hosts_brea`；用法：
  `$env:SSH_ASKPASS="<askpass文件>"; $env:SSH_ASKPASS_REQUIRE='force'; $env:DISPLAY='1'; ssh -p <端口> -o "UserKnownHostsFile=<known_hosts>" -o StrictHostKeyChecking=accept-new -o PubkeyAuthentication=no -o PreferredAuthentications=password -o NumberOfPasswordPrompts=1 root@<host> '<cmd>'`
  （`%TEMP%\xu-ssh\ssh-go.ps1 -Cmd '<cmd>' -HostAlias aws|brea` 是现成封装）。**不要把密码/token 打出来**。
  另有 `%TEMP%\xu-ssh\gh-token.txt`（GitHub API token）。
- **本机 Windows**：`C:\Program Files\XuOne-2\`（xuone-client.exe、xu.exe、kcp.yaml、xu-client.yaml、kcp-brea.yaml、xu-client-brea.yaml、kcp-sglite.yaml、xu-client-sglite.yaml）。
  计划任务：`XuOneClient2`(TCP 主)、`XuOneUdpClient`(UDP 主)、`XuOneClient-brea`(1082)、`XuOneUdpClient-brea`(10809)、`XuOneClient-sglite`(1083)、`XuOneUdpClient-sglite`(10810)。
  日志：`C:\ProgramData\XuOne\logs\`（client.log、xu-client.log、xu-client-brea.log、xu-client-sglite.log）。
  FlClash 0.9.6（`D:\sof\FlClash-0.9.6\FlClash.exe`），混合代理端口 **7890**（开着），profile：`C:\Users\Administrator\AppData\Roaming\com.follow\clash\profiles\388840275826446336.yaml`（节点 xu-one-tcp 1081 / xu-udp 10808 / xu-brea-tcp 1082 / xu-brea-udp 10809 / xu-sglite-tcp 1083 / xu-sglite-udp 10810）。
- 脚本：`scripts/install-server.sh`（新服务器一键，默认 cc=rate 自适应）、`scripts/onekey-windows.bat`（Windows 一键升级；`-Node <name> -Ssh root@host` 加节点；自动探测本地代理 7890）、`scripts/xuone-add-node.bat`（交互式加节点，GBK 编码）。

## 2. UDP（xu）当前配置

服务端 `/etc/xu/server.yaml`：

```yaml
listen: "[::]:4433"
auth_window: 30
dial_timeout: 10
cc: rate          # 自研拥塞控制
down_mbps: 0      # 0 = 自适应
transport: auto   # ListenAuto，同时接 auto/quic/udpfec
```

客户端 `C:\Program Files\XuOne-2\xu-client.yaml`：

```yaml
server: "[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]:4433"
sni: "xu"
insecure: true
socks5: "127.0.0.1:10808"
auth_window: 30
cc: rate
up_mbps: 0
transport: udpfec
```

`xu/internal/transport/quic.go` 关键项：`fecQUICConfig()` → `InitialPacketSize = 1400`（线上 + fecconn.Overhead 18 字节 = 1418，+IP/UDP 头仍 <1500）、`DisablePathMTUDiscovery = true`；流控 `InitialStreamReceiveWindow 8MB / Max 32MB / InitialConnection 16MB / Max 64MB`；`KeepAlivePeriod 15s`、`MaxIdleTimeout 60s`；UDP socket 收发缓冲 4MiB（`udpBufSize`）。

`xu/internal/fecconn/fecconn.go`：K=10 数据分片、maxM=20、`parityFor(k, loss)` 目标「整组修不回 <2%」（loss<0.2% 时 m=0 即不加冗余）、`FlushAfter=5ms`、`holdFor=30ms`、丢包率 500ms 回报（tReport）。

## 3. 已做过的 UDP 修复/优化（都已提交）

1. **autoCC cwnd 1MiB 上限**（`autoMaxCwnd`）：FEC 藏住丢包后 BBR STARTUP 把 cwnd 吹到 12.5MB → RTT 1–3s 雪崩。
2. **udpfec 坏通道 watchdog**：DATAGRAM 回显 1/s 探测，8s 无回显 → 回 QUIC + 15min 冷却（`fecBlockUntil`）。
3. **FEC 路径 socket 4MiB 缓冲**。
4. **quic-go 流控泄漏**：`Stream.Close()` 只关发送向 → 中止流未读数据占死连接级 MAX_DATA（64MB）→ 客户端 `tunnelStream.Close()` 追加 `CancelRead(0)`，服务端对称。
5. **FEC parity 目标 0.5% → 2%**（5–6% 丢包时少带 1 个修复包，线上冗余 ~1.4×→~1.15×）。
6. **自研 `cc: rate`**（新文件 `xu/internal/transport/rate_cc.go`，`quic.go` 的 `SetCC` 增加 `case "rate"`）：
   - 固定档（mbps>0）：hysteria brutal 的 pacing + **cwnd 硬上限 4MiB**（防 `cwnd=bps×rtt×2` 正反馈）。
   - **自适应档（mbps<=0）**：自建 token-bucket pacer（burst = max(4ms×bps, 10×MTU)），cwnd = 2×bps×srtt 封顶 4MiB；每 **250ms** 一个窗口做 AIMD：
     - 统计 acked/lost 包、acked 字节；`delivered = ack字节/dt`，`sentRate = 本窗口 sent 字节/dt`；
     - `busy = sentRate >= 0.8×bps`（饱和窗口）；**app-limited 窗口（下载间隙/握手）不判定**；
     - `down` 条件（busy 才看后两条）：`loss > 6%`；`srtt > 2×minRTT`；`delivered < sentRate×0.65`；
     - down：`bps ×= 0.85`（连续 down 最多 4 次，之后再 down 不再砍；`downStreak>=2` 且 busy 时 `bps = delivered×1.05` 硬收口）；非 down：`delivered > bps` 直接抬到 delivered，且 busy 且 loss<1.5% 时 `bps ×= 1.15`；
     - 范围 1–30 MB/s（`rateAdaptMaxBps=30<<20`），起始 8 MB/s。
7. **RTT 判据 1.5×→2×minRTT**、硬收口需连续 2 个 down（修高 RTT 线路锯齿：破云 190ms 时 1.5× 被抖动反复触发，bps 3→1→3 循环，只有 1.6–1.9MB/s → 修后 5.3–7.6MB/s）。
8. **`XU_AUTO_DEBUG` 诊断**（默认关）：`xu rate[dbg]: bps=.. delivered=.. sent=.. busy=.. loss=.. down=.. srtt=.. inflight=.. cwnd=..`、`xu fec[dbg]: groups/s=.. innerPkts/s=.. parityPkts/s=.. redundancy=.. loss=.. lastM=..`、`xu auto[dbg] server conn ...: sent=.. recv=.. lost=.. rtt=.. cwnd=..`、流事件日志。

## 4. 实测数据（AWS，proof.ovh.net 100MB 单流，curl --socks5-hostname 127.0.0.1:10808）

- 稳态（服务端日志）：`delivered=30.0MB/s, loss 0, srtt 62ms, inflight≈1.7MB`；网卡 tx ≈ 33.5MB/s（≈268Mbps，含 ACK 等）。
- 30MB/s 档自适应（16 次）：14.2 / 14.4 / 14.4 / 13.9 / 14.6 / 17.4 / 18.0 / 4.6(异常) / 18.1 / 17.2 之类，均值 ~14.5–16，**其中 3 次触发下文“10s 假死”**。
- 26MB/s 档（10 次）均值 ~15.8，无假死；24MB/s 档（10 次）均值 15.4，无假死。
- 同刻 TCP 主链路（1081）：15.3–19.1（另一天 19.7–25）。
- 破云（RTT 190ms）：UDP 5.3 / 7.6  vs TCP 7.4。
- 早期 `cc: auto`（1MiB cap）：AWS 11–12.6；`cc: brutal` 定速 190/230：15–19（230 时 18–19，但会撞下面的假死）。
- 固定 230Mbps（cc: rate 固定档）曾稳定 18–19MB/s，是“特调”的最好成绩。

## 5. 关键：尚未解决的问题（为什么 UDP 还是比 TCP 慢）

### 5.1 **高码率下约 10 秒的“半死”停顿**（最大嫌疑）
- 触发：pacing ≥ ~26–30MB/s（线上 ≥ ~230–268Mbps）。30MB/s 档 16 次 3 次、固定 230（=28.75MB/s）6 次 2 次；24–26MB/s 档 26 次 0 次（统计相关）。
- 现象（服务端日志）：突然 `loss` 20–50%、`srtt` **线性**涨 0.2s→8.9s、`inflight` 死死顶在 cwnd 4MiB、`sent` 只剩 0.3–0.5MB/s；~9–10s 后一次性恢复并突发补包。
- 网卡计数（`/sys/class/net/ens5/statistics/tx_bytes` 每 0.25s 采样）：停顿期间服务器 tx 只有 0.2–1MB/s → **服务器没在发**，不是网卡/socket 缓冲堆积；是 CC 被“cwnd 满 + srtt 被拉大到 loss 检测变慢”卡死，加上**线路侧对持续高码率 UDP 的限速/丢包**（推断）。
- 破云/其它线路未验证是否同样。
- 规避：上限压到 26MB/s（`rateAdaptMaxBps = 26<<20`）能避免，但稳态就比 TCP 低。

### 5.2 每个新连接的 ~2s 爬坡
服务端日志 `delivered` 每 250ms 翻倍：0.2→0.4→0.9→2→4→9→18→30，约 2s 才到满速。**不是隧道本身**（TCP 链路同样的爬坡），是服务端到源站（OVH）新 TCP 连接的慢启动（~250ms RTT）。100MB 测速均值被这段拖低 25–30%。真实 YouTube 长连接不受影响。

### 5.3 TCP 主链路上限更高
TCP brutal 声明 300Mbps + auto_tune，稳态能 ~25–30MB/s；UDP 被 30MB/s 上限（撞 5.1）卡住。用户体感 TCP 更快。

### 5.4 其他未决
- SGLite 的 TCP 4000 超时（与 UDP 无关，未查）。
- 破云/多节点未做系统测速对比。

## 6. 建议的下一步（可自由发挥）

1. **查清 5.1 的根因**：在停顿发生时抓两端 tcpdump / 看客户端收到了多少包（是丢在路上还是客户端没 ACK）；看是否 qdisc/运营商对 UDP 限速；试 28MB/s 是否也会撞。
2. **让 CC 对停顿更鲁棒**：srtt 被拉大时 loss 检测变慢 → 可加“连续 500ms 无新 ack 则硬重置 cwnd/inflight（或触发 PTO）”；或 cwnd 上限降到 2MiB 减少“卡死的在途量”。
3. **突破 30MB/s 上限**：如果 5.1 是外部限速，探索更平滑的 pacing（避免突发）、或换个思路 deemph（例如限速下用更小 MTU? 更大?）、或验证是 pps 还是 bps 触发（MTU 1200→1400 曾把 pps 降 14%）。
4. **对齐 TCP 的“动态 300Mbps”**：自适应上限目前 30MB/s，可试着在无丢包/低 srtt 时往 33–37MB/s 探。
5. **FEC 层**：K/m 参数、ack 频率、DATAGRAM 等可调；也可对比 `transport: quic`（不走 FEC）在干净线路上的表现。
6. **真实体感测试**：最准确的是让用户用 FlClash 的 xu-udp 节点看 YouTube 4K 拖动；自己测可用 curl + 服务器 journal。

## 7. 常用命令备忘

```powershell
# 本地测速（10808=UDP主, 1081=TCP主, 10809/1082=破云, 10810/1083=SGLite）
curl.exe -s -o NUL -w "%{http_code} %{speed_download}B/s %{time_total}s\n" --socks5-hostname 127.0.0.1:10808 --max-time 60 https://proof.ovh.net/files/100Mb.dat
# 烟测
curl.exe -s -o NUL -w "%{http_code}\n" --socks5-hostname 127.0.0.1:10808 --max-time 20 https://www.gstatic.com/generate_204

# 构建
cd E:\ai\Xu-one\Xu-One\xu
$env:GOTOOLCHAIN='auto'; $env:GOPROXY='https://goproxy.cn,direct'; $env:CGO_ENABLED='0'
$env:GOOS='linux';  $env:GOARCH='amd64'; go build -trimpath -ldflags "-s -w" -o ..\dist\xu-linux-amd64 .\cmd\xu
$env:GOOS='windows'; $env:GOARCH='amd64'; go build -trimpath -ldflags "-s -w" -o ..\dist\xu-windows-amd64.exe .\cmd\xu

# 部署 AWS（先 scp 到 /tmp/xu-new，再 install + 重启 xu）
# 本机：拷贝到 C:\Program Files\XuOne-2\xu.exe 后
schtasks /End /TN XuOneUdpClient ; schtasks /Run /TN XuOneUdpClient
# 开调试（AWS）:  ssh 执行 systemctl set-environment XU_AUTO_DEBUG=1 && systemctl restart xu；用完 systemctl unset-environment XU_AUTO_DEBUG
# 看服务端日志（注意 AWS journal 是 UTC，本地=UTC+8）:
#   journalctl -u xu --since "-3 min" --no-pager -o cat | grep -E "xu rate\[dbg\]|xu fec\[dbg\]"
```

## 8. 关键文件

- `xu/internal/transport/rate_cc.go` — 自研 cc: rate（固定档 + 自适应档）★
- `xu/internal/transport/quic.go` — SetCC、fecQUICConfig（包长 1400）、udp 缓冲
- `xu/internal/transport/auto.go` / `auto_cc.go` — auto/udpfec 切换与 watchdog、旧 autoCC(1MiB cap)
- `xu/internal/fecconn/fecconn.go` — FEC 层（parityFor、fec debug）
- `xu/internal/client/*`、`xu/internal/server/*` — SOCKS5 / 流封装 / 统计日志
- `HANDOFF.md` — 完整变更流水（顶部最新；含每轮实测数字）
- `THIRD_PARTY_NOTICES.md` — 许可证与 fork 修改说明（改 xu 要补记）
- `docs/releases/v0.7.*.md`；`scripts/install-server.sh`、`scripts/onekey-windows.bat`、`scripts/xuone-add-node.bat`
