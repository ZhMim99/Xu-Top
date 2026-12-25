# HANDOFF-UDP —— Xu-One UDP 链路（xu）性能改进交接说明

> 本文件是 UDP 链路性能任务的完整交接说明（全文自 Xu-One 仓库 `docs/HANDOFF-UDP.md` 迁移至本项目，作为 Xu-Top 的任务基线）。

## 任务

改进 Xu-One 的 **UDP 链路（xu）** 性能。目标：追上/超过 TCP 主链路。用户最终只看 **YouTube 4K 真实体感**，测速只是参考。

## 约束（必须遵守）

- 中文、简洁；不打印任何 PSK/密码/token。
- 改前先备份。
- 改端口/防火墙/其它协议/SGLite 前必须先问用户。
- 不动 TCP 主链路（`internal/kco`、`xuone-*`）。
- 不擅自发 Release（先问）。
- FlClash 保持运行。
- 每轮改动更新 `HANDOFF.md` + `THIRD_PARTY_NOTICES.md` 并 commit+push main。

## 仓库/部署

- 代码仓库：`E:\ai\Xu-one\Xu-One\`，分支 `port-kcp-over-tcp`，remote `github`（github.com/ZhMim99/Xu-One，main 最新 `a97e41d`），最新 Release v0.7.3，整体 AGPL-3.0（原 MIT 在 `LICENSE-Xu-One-MIT` 要保留）。
- TCP 主链路：`internal/kco`（kcp-over-tcp v1.6.1 移植）+ `cmd/xuone-client|server`，配置 `/etc/xu-one/kcp.yaml`、`C:\Program Files\XuOne-2\kcp.yaml`，端口 TCP 4000，本地 SOCKS 1081，brutal 300Mbps + auto_tune。
- UDP 链路：嵌套模块 `xu/`（Xu v0.7.2 + 大量修改，版本串 `0.7.3-xuone.1`），`xu/cmd/xu`；服务端 `/etc/xu/server.yaml`（UDP 4433），客户端 `C:\Program Files\XuOne-2\xu-client.yaml`，本地 SOCKS 10808。
- 服务器：
  - AWS（主）`[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]`:51557 root，`xu.service`；
  - 破云 `38.247.26.28`:31266 root（生产机，别动别的服务，节点 brea：本地 1082/10809）；
  - SGLite `2407:d840:21:114:514::60`（UDP 10810 正常，TCP 4000 超时未查）。
- SSH 用 `%TEMP%\xu-ssh\askpass-aws.cmd` / `askpass-brea.cmd` + `known_hosts_*`（`SSH_ASKPASS`/`SSH_ASKPASS_REQUIRE=force`/`DISPLAY=1`，`PubkeyAuthentication=no`）；`%TEMP%\xu-ssh\ssh-go.ps1 -Cmd '<cmd>' -HostAlias aws|brea` 是现成封装；GitHub token 在 `%TEMP%\xu-ssh\gh-token.txt`。
- 本机任务：`XuOneClient2`(1081)、`XuOneUdpClient`(10808)、`XuOneClient-brea`(1082)、`XuOneUdpClient-brea`(10809)、…sglite(1083/10810)；日志 `C:\ProgramData\XuOne\logs\`；FlClash 0.9.6 混合端口 **7890** 开着，profile `%APPDATA%\com.follow\clash\profiles\388840275826446336.yaml`。

## UDP 当前配置

- 服务端 `cc: rate` + `down_mbps: 250`（定速档，第9轮探得的最高可用值；第6轮起为 230；备份 server.yaml.bak-rate230 / .bak-rate230-r6）+ `transport: auto`；
- 客户端 `cc: rate` + `up_mbps: 20`（第6轮起；备份 xu-client.yaml.bak-pre20）+ `transport: udpfec`；
- `fecQUICConfig` 里 `InitialPacketSize=1400`（线上 1418）；
- 流控 8MB/32MB/16MB/64MB；socket 缓冲 4MiB；
- fecconn K=10、parity 目标 2%、FlushAfter 5ms、holdFor 30ms。

## 已做（都提交了）

1. autoCC cwnd 上限 1MiB（FEC 藏丢包后 BBR 吹到 12.5MB→RTT 雪崩）；
2. udpfec DATAGRAM watchdog（8s 无回显回 QUIC + 15min 冷却）；
3. FEC socket 4MiB；
4. quic-go `Stream.Close` 流控泄漏 → `CancelRead(0)` 双端；
5. parity 目标 0.5%→2%；
6. 自研 **`cc: rate`**（`xu/internal/transport/rate_cc.go`）：固定档 brutal+4MiB cwnd 上限；**自适应档** = token-bucket pacer（burst max(4ms×bps, 10×MTU)）+ cwnd=2×bps×srtt 封顶 4MiB + 250ms 窗口 AIMD：起始 8MB/s、上限 30MB/s，`busy = sent ≥ 0.8×bps` 才判定，down：loss>6% 或 srtt>2×minRTT 或 delivered<sent×0.65（×0.85，连续最多 4 次；第 2 次起可 `bps=delivered×1.05`），非 down：delivered>bps 就抬到 delivered、busy 且 loss<1.5% 时 ×1.15；
7. RTT 判据 1.5×→2×minRTT（修破云 190ms 锯齿：1.6→5.3–7.6MB/s）；
8. `XU_AUTO_DEBUG` 诊断（`xu rate[dbg]`、`xu fec[dbg]`、`xu auto[dbg] ... conn`）。

## 实测（AWS，proof.ovh 100MB 单流）

- 稳态 delivered=30.0MB/s、loss 0、srtt 62ms、网卡 tx≈33.5MB/s；
- 自适应 10–16 次均值 ~14.5–16（26MB/s 档 ~15.8、24 档 15.4 都无假死）；同刻 TCP 1081 = 15.3–19.1；
- 破云 UDP 5.3/7.6 vs TCP 7.4；以前固定 230Mbps 定速最好 18–19。

## 未解决（UDP 还是慢的根因）

1. **高码率下 ~10s 假死**：pacing ≥ ~26–30MB/s（线上 ≥230–268Mbps）时会出现（30 档 3/16，固定 230 2/6；≤26MB/s 26 次 0 次）。日志：loss 20–50%、srtt 线性涨到 8.9s、inflight 死顶 4MiB cwnd、sent 只剩 0.3–0.5MB/s；网卡计数显示**服务器根本没在发**（不是 socket/网卡堆积），~10s 后一次性恢复。怀疑线路侧对持续高码率 UDP 限速/丢包 + CC 被"cwnd 满 + srtt 拉大导致 loss 检测变慢"卡死。现在只能靠把上限压到 26MB/s 规避。
2. **每新连接 ~2s 爬坡**：是服务端→源站 TCP 慢启动（TCP 链路一样），不是隧道问题。
3. TCP brutal 300Mbps+auto_tune 稳态 25–30MB/s，UDP 被 30MB/s 上限（撞 1）卡住。

## 最终决策（2026-07-26 第 7 轮后）：接受现状

- 用户实测 YouTube 4K seek 峰值：UDP ~218K Kbps（= down_mbps 230 天花板）vs TCP ~313K（brutal 300 + auto_tune 无盖）。
- `down_mbps: 300` 试验三连全崩（3.5–4.3MB/s），与 A+B、burst 桶同签名：本机为突发型实例，UDP 持续 ≥~240Mbps 即撞 ENA 额度墙。**三次独立实验一致，此路物理不可达，换固定带宽实例是唯一解（有成本，未采用）。**
- 用户决定：**接受现状**——UDP buffer health 25.6s > TCP 17.7s、掉帧 0/2132，流畅度不差，差距仅在 seek 瞬间峰值；重 4K 场景可走 TCP 1081。
- 已知遗留（不阻塞）：① 坏轮 ~1/3（疑似累计性限流），坏轮时冷却 30–60s 可恢复；② 服务端重启后头 1–2 次下载爬坡偏慢（warm-up 探针方案备用）；③ 定速档：250 为实测最高可用档（第9轮 250 五连+三连全好，均值 ~19.6 略优于 230 的 ~18.7；260 五连全崩 4–9MB/s），红线 ≥260。
## 建议下一步（历史存档，已被上方决策取代）

- 抓 tcpdump 定位 5.1 是否真丢在路上/客户端没 ACK；
- 给 CC 加 ">500ms 无新 ack 就硬重置 cwnd/PTO" 之类的解卡；
- 试 cwnd 上限降到 2MiB；
- 试 28MB/s 是否也触发；
- 研究是 bps 还是 pps 触发限速；
- 无丢包时把上限探到 33–37MB/s；
- 调 FEC K/m、ack 频率；
- 必要时对比 `transport: quic`。

## 命令

- 测速：`curl.exe -s -o NUL -w "%{http_code} %{speed_download} %{time_total}\n" --socks5-hostname 127.0.0.1:10808 --max-time 60 https://proof.ovh.net/files/100Mb.dat`
- 构建（Linux 服务端）：`cd xu; $env:GOTOOLCHAIN='auto';$env:GOPROXY='https://goproxy.cn,direct';$env:CGO_ENABLED='0';$env:GOOS='linux';$env:GOARCH='amd64'; go build -trimpath -ldflags "-s -w" -o ..\dist\xu-linux-amd64 .\cmd\xu\`（Windows 换 GOOS=windows → `dist\xu-windows-amd64.exe`）
- AWS 部署：scp→`install -m0755 /tmp/xu-new /usr/local/bin/xu.new && mv -f ... && systemctl restart xu`
- 本机换 `C:\Program Files\XuOne-2\xu.exe` 后 `schtasks /End|/Run /TN XuOneUdpClient`
- 开调试：`systemctl set-environment XU_AUTO_DEBUG=1; systemctl restart xu`（journal 是 UTC）
- 日志：`journalctl -u xu --since "-3 min" --no-pager -o cat | grep -E "xu rate\[dbg\]|xu fec\[dbg\]"`

## 关键文件

- `xu/internal/transport/rate_cc.go`★、`quic.go`、`auto.go`/`auto_cc.go`
- `xu/internal/fecconn/fecconn.go`
- `xu/internal/client|server/`
- `HANDOFF.md`（历史流水）、`THIRD_PARTY_NOTICES.md`
- `docs/HANDOFF-UDP.md`（本说明全文）
