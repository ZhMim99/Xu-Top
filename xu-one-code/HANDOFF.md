# Xu-One 工作交接（2026-12-24）

> 仅记录公开配置、部署/回退步骤和实测数据；**不含 PSK、证书私钥、密码、SSH 凭据**。

## 0.000000000000000000 2026-12-25 凌晨 8：MTU 1400 + 自适应放宽 RTT 判据；一键脚本适配新配置；破云节点上线

- `xu/internal/transport/quic.go`：`fecQUICConfig` `InitialPacketSize` 1200 → **1400**（线上 1418 + IP/UDP 头 < 1500）。同吞吐 pps 降 ~14%，头开销更小。
- `xu/internal/transport/rate_cc.go`：
  - `rateAdaptMaxBps` 26 → **30MB/s**（MTU 变大后 pps 从 ~26.3k 降到 ~22k，之前“≥230Mbps/26.5k pps 触发线路 UDP 限速”的担心待再观察）。
  - RTT 排队判据 `srtt > 1.5×minRTT` → **2×minRTT**；`delivered×1.05` 硬收口只在**连续 2 个 down 窗口**时触发。原因：破云 RTT 190ms，1.5× 阈值被抖动（260–330ms）反复触发，bps 一直 3→1→3 锯齿，单流只有 1.6–1.9MB/s。放宽后破云 UDP **5.3 / 7.6 MB/s**（同刻破云 TCP 7.4）。
  - AWS 复测（新包）：15.4 / 15.8 / 15.2 / 15.5 / **20.0** MB/s，无回退。
- `scripts/install-server.sh`：默认 `XU_CC=rate`（自适应定速）+ 生成 `down_mbps: 0`；客户端配置包 `transport: udpfec` + `up_mbps: 0`；`XU_CC` 允许 `rate`。
- `scripts/onekey-windows.bat`：新增 **追加节点模式** `onekey-windows.bat -Node <name>`：读 `client-configs-<name>\{kcp.yaml,xu-client.yaml}`，把本地端口改写成 1082(TCP)/10809(UDP)（可 `-TcpPort/-UdpPort` 覆盖），写 `kcp-<name>.yaml`/`xu-client-<name>.yaml`，建任务 `XuOneClient-<name>`/`XuOneUdpClient-<name>`（日志 `client-<name>.log`/`xu-client-<name>.log`），并**自动把节点写进 FlClash 配置**（profiles/*.yaml 里含 xu-one-tcp 的那份，备份后插入 `xu-<name>-tcp`/`xu-<name>-udp` 到 proxies 与 🚀 节点选择 组），最后烟测 204。
- **破云已上线**（用更新后的 install-server.sh，`XU_ADDR=38.247.26.28`）：`/etc/xu-one/kcp.yaml` TCP 4000、`/etc/xu/server.yaml` UDP 4433（cc: rate + down_mbps: 0），`xu-one.service`/`xu.service` active；破云 INPUT policy accept，无需改防火墙。客户端配置包在 `/etc/xu-one/client-bundle`；本地已放 `C:\\Users\\Administrator\\xuone-upgrade\\client-configs-brea\\`，并已跑 `onekey-windows.bat -Node brea` → 任务 XuOneClient-brea（1082）/ XuOneUdpClient-brea（10809）运行中，FlClash profile 已含 xu-brea-tcp / xu-brea-udp（需在 FlClash 里重新载入）。
- 本地 `C:\\Program Files\\XuOne-2\\` 现为：xu.exe 终版、xu-client.yaml（AWS udp 10808）、xu-client-brea.yaml（破云 10809）、kcp-brea.yaml（破云 1082）。

## 0.00000000000000000 2026-12-25 凌晨 7：自适应定速档 v3 完成（cc: rate + 0 → 自适应，AWS 生效）

- `xu/internal/transport/rate_cc.go` 自适应档定稿（`cc: rate` 且 down_mbps/up_mbps = 0）：
  - 每 250ms 一个窗口，按 acked/lost 包与 acked 字节统计 delivered；只有“饱和窗口”（本窗口 sent ≥ 0.8×bps）才用 delivered / RTT 判拥塞，下载间隙、请求握手等 app-limited 窗口不调 bps（修掉“下载结束 delivered 骤降 → 误判 down → bps 从 30 一路砍到 12”的锯齿）。
  - delivered 判据改为 `delivered < sent×0.65`（与实测发送比，而不是与 bps 比）：加速期 sent 领先 delivered 约 1 RTT，旧判据会在每次爬坡末尾误把 bps 砍 15%。
  - 上行步长 1.06→1.15/250ms（8→26MB/s 约 2.5s）；下行 0.85；连续 down 最多 4 次（`rateAdaptMaxCuts`）后不再往地板砍（线路中断≠拥塞）；非 down 窗口若 delivered > bps 直接抬到 delivered（中断后 1 个窗口回到原速，不再从 1MB/s 慢慢爬）。
  - 上限 `rateAdaptMaxBps` = 26MB/s（208Mbps，线上 ~232Mbps）。实测 30MB/s（线上 ~268Mbps）会周期性触发线路 UDP 限速：约 10s 内服务器 tx 只有 0.3~0.5MB/s、丢包 20~30%、srtt 线性涨到 8~9s、inflight 顶在 4MiB，然后 ~1s 内恢复；固定 230（=28.75MB/s）也会（2/6 次），24~26MB/s 与固定 208 共 26 次里没再出现。
- `xu/internal/fecconn/fecconn.go`：新增 `XU_AUTO_DEBUG` gated 的 `xu fec[dbg]` 统计行（每 500ms：groups/s、innerPkts/s、parityPkts/s、冗余倍数、对端报告 loss、m）；仅诊断用，默认关闭。`parityFor` 目标 2% 不变。
- 实测（AWS，ovh 100MB 单流）：
  - 自适应@26（10 次）：14.2 / 14.4 / 14.4 / 13.9 / 14.6 / 17.4 / 18.0 / 4.6(源站侧慢，非丢包) / 18.1 / 17.2；稳态日志 delivered=26.0MB/s、loss 0、srtt 62ms。
  - 自适应@24（10 次）：13.1 / 16.4 / 13.4 / 17.2 / 15.3 / 17.1 / 13.7 / 17.1 / 16.4 / 14.5，无异常。
  - 自适应@30（16 次）：均值 ~14.5，其中 3 次触发上面的线路限速（5~7MB/s、17~21s）。
  - 同刻 TCP 主链路（1081）：17.2 / 17.7 / 17.1 / 15.3（另一组 19.1 / 15.0 / 15.7）。
  - 结论：UDP 自适应档与 TCP 同一档（100MB 小文件都被源站 TCP 慢启动 ~2s 拖低均值；稳态两者都 ~20–26MB/s）。
- 最终部署：AWS `/etc/xu/server.yaml` = `cc: rate` + `down_mbps: 0`（备份 `/etc/xu/server.yaml.pre-adapt3`）；`XU_AUTO_DEBUG` 已 unset；本机 `xu-client.yaml` = `cc: rate` + `up_mbps: 0` + `transport: udpfec`；`C:\Program Files\XuOne-2\xu.exe` 已是终版；调试任务 XuOneUdpClientDbg 已删除，XuOneUdpClient 正常运行（日志 C:\ProgramData\XuOne\logs\xu-client.log）。
- 未解决：上面“线路 UDP 限速”现象（30MB/s 档 10s 假死）根因不在本栈（两端 wire 计数、FEC、CC 日志都在诊断里），推测是运营商/云侧对持续 >230Mbps UDP 的限速，已用 26MB/s 上限规避。

## 0.0000000000000000 2026-12-25 凌晨 6：自适应定速档尝试（失败，已回滚；AWS 回固定 230）

- 新增（未保留）：`cc: rate` + `down_mbps: 0` 自适应档 —— 自建 token-bucket pacer + 每 250ms 按丢包/RTT 的 AIMD（初始 6MB/s、±6%/15%、区间 1–30MB/s、cwnd=2×bps×rtt 封顶 4MiB）。
- 破云实测：rate@230 只有 3.1–3.8MB/s（确认必须自适应）。
- AWS 实测自适应：**11.4 / 9.6 / 3.9 / 14.8 MB/s，不收敛**；xdgb 日志：FEC 把丢包修没 → loss 恒 0 → bps 涨到 30 封顶；同时自建 pacer 在目标 30MB/s 时实际只发 ~8k pkt/s(9.6MB/s)（cwnd 4MB/rtt 64ms 均非约束）→ pacer 有 bug 待查。
- 已回滚：`git checkout` 掉 rate_cc.go/quic.go 的改动（仍 `654a9d9` 版本 = 固定档），AWS down_mbps 回 230、client up_mbps 20；复验 18.0/18.6/18.6MB/s；破云临时服务端已清理。
- 下一步自适应思路：反馈信号换成 delivery-rate 对比 pacing / RTT 排队（loss 被 FEC 隐藏不可靠）；并先修好 pacer 的速率不足问题。

## 0.000000000000000 2026-12-25 凌晨 5：微调 —— rate@230 + FEC parity 目标 0.5%→2%

- `xu/internal/fecconn/fecconn.go` `parityFor`：整组修不回概率目标 0.5% → **2%**（偶发修不回交 QUIC 正常重传）。5–6% 丢包时 m 少 1 → 线上冗余 ~1.4× → ~1.15×。
- AWS `/etc/xu/server.yaml`：`down_mbps: 220 → 230`（仍 `cc: rate`）；本机不变（`cc: rate`, up 20, transport udpfec）。
- 实测（rate230 + FEC 2%）：9.13（重启首连·爬坡）/ **18.87 / 18.12 / 18.73** / UDP again **18.92** MB/s；服务端稳态 rtt 60ms、cwnd 3.46MB、线上 ~18k pkt/s=21.6MB/s；启动瞬间一次 rtt 3.48s 尖峰（lost 291→1746）后恢复。同刻 TCP 1081：4.16（波动）/ 19.14 MB/s。
- 备注：服务端重启/重连后头 1–2 次下载会慢（6–9MB/s 爬坡，然后回到 16–19）。`XU_AUTO_DEBUG` 已清；`go test ./internal/fecconn` ok。

## 0.00000000000000 2026-12-25 凌晨 4：自研定速 cc: rate（rateCC）上线 —— UDP 追到 TCP 同一档

- 新代码 `xu/internal/transport/rate_cc.go`：`rateCC`（`cc: rate`）。沿用 brutal 的定速 pacing（bps/ackRate，ackRate 下限 0.8），但加 **cwnd 硬上限 4MiB**，修掉 hysteria 的 `cwnd = bps×rtt×2` RTT 正反馈（220 曾把 cwnd 吹到 178MB → 崩塌）。`quic.go` SetCC 增加 `case "rate"`（mbps 取 down_mbps/up_mbps）。
- 部署：AWS `/etc/xu/server.yaml`：`cc: rate` + `down_mbps: 220`；本机 `xu-client.yaml`：`cc: rate` + `up_mbps: 20` + `transport: udpfec`（备份 %TEMP%\\xu-ssh\\xu-client.yaml.pre-rate）。`XU_AUTO_DEBUG` 已清。
- 测试：
  - **rate@220**：14.4 / 13.9 / 14.8 / 18.4 MB/s；服务端统计 rtt 58–59ms 稳、lost=0、cwnd 3.21MB（<4MiB）、线上 23k pkt/s=27.6MB/s；重启后首连 4.79（慢启动段）之后 14.4/18.4/15.4。
  - **交替同刻对比**：UDP 17.4 vs TCP 15.5；UDP 13.7 vs TCP 19.0 → 互有胜负、同一档（线路本身 14–19 波动）。
  - **rate@250**：不稳（rtt 5.3s、lost 2585；cwnd 被 4MiB 顶住未爆，之后恢复 19.7/18.8；前两次 5MB/s）→ 220 是当前稳定档。
- 备注：服务端重启后第一次请求因旧连接已死会 15s 超时再重连（既有行为）。

## 0.000000000000 2026-12-25 凌晨 3：UDP 改 cc: brutal @190Mbps → 15–16.5MB/s（逼近 TCP 19.7）

- 翻 journal 发现：之前 brutal@150 时稳态段 cwnd 2.33MB、rtt 62ms、lost=0、15.7k pkt/s=18.8MB/s 线上 → brutal 能跑满声明带宽（当时 curl 均值低是含爬坡）。
- 复测（客户端 transport: udpfec + cc brutal, up_mbps 20；服务端 cc brutal + down_mbps 逐档）：
  - 150：14.05 / 13.84 / 14.06 / 13.95 MB/s（稳）
  - **190：15.92 / 13.32 / 16.21 / 16.00，随后 13.8 / 16.5 / 16.5 → 约 15–16.5（最佳）**
  - 205：14.09 / 15.94 / 15.40 / 14.26（没更好）
  - 220：11.4 / 18.2 / 7.9 不稳（RTT→3.2s 时 hysteria 公式 cwnd=bps×rtt×2 涨到 178MB 正反馈）
  - 另试 transport: quic + brutal（想省 FEC 开销）：1.3–1.5MB/s（对 auto 服务端走 legacy 路径，慢）→ 弃
- 差距分析：brutal@190 线上 23.8MB/s，FEC 冗余 ~1.4×（loss 5–7% → parity m≈4）→ 载荷 ~16；TCP 19.7 无此开销。想再抬可把 parity 目标 0.5%→2%（约 +8%）等，收益有限。
- **最终配置（已生效）**：AWS `/etc/xu/server.yaml`：`cc: brutal` + `down_mbps: 190`（备份 `server.yaml.pre-brutal2`）；本机 `xu-client.yaml`：`cc: brutal` + `up_mbps: 20` + `transport: udpfec`（备份 %TEMP%\\xu-ssh\\xu-client.yaml.pre-brutal2）。`XU_AUTO_DEBUG` 已清；代码未改（v0.7.1）。
- 验证：10808→204 / 16.55MB/s；1081→204。
- 备注：brutal 定速+ackRate 反馈（钳 0.8，最多 ×1.25）；若线路劣化可回 `cc: auto`。

## 0.00000000000 2026-12-25 凌晨 2：RTT 自适应 cwnd 尝试（失败，已回滚）

- 方案：autoCC 把固定 1MiB 上限换成 dynCap（1MiB→4MiB），每 100ms 调一次：srtt≤minRTT+3ms → +256KiB；srtt≥minRTT+20ms → ×3/4；中间保持。
- 结果：**灾难性**。dynCap 100ms +256KiB 涨太快：3 秒内 1MiB→4MiB（日志 cwnd 1048576→2028602→3231680→4194304）；BBR 仍在 STARTUP（pacing 2.885×）→ 瞬间 ~27k pkt/s 爆发 → 队列爆 → RTT 0.8→15s → lost 5000+ → BBR 自身 cwnd 塌到 ~9KB → 吞吐掉到 1.6–3.3MB/s，30s 下不完 100MB。
- 结论：RTT 反馈滞后，单靠它收不住；放开 cwnd 就会触发 BBR STARTUP 爆发。另外从 1MiB 稳定态数据看：in-flight≈11.1MB/s×0.062s≈0.69MB < 1MiB 上限 —— 稳态下 cwnd 并非完全吃满，**限速更多是 BBR 的 pacing/bw 估计（~11MB/s）**，不是单纯 cap。
- 已回滚：`git checkout -- xu/internal/transport/auto_cc.go`；两端重建部署 v0.7.1；`XU_AUTO_DEBUG` 已清；回滚后测速 **12.6MB/s**（104.86MB/8.31s）✓。

## 0.0000000000 2026-12-25 凌晨：破云 brea.cloud 对照实验 —— ~11MB/s 不是 AWS 限制，是 1MiB cwnd 上限

- 方法：把同一份 xu（v0.7.1 构建）临时放到破云（38.247.26.28，root，SSH 31266；一次性的 /tmp/xu-test + /tmp/xu-test-server.yaml，UDP 4433），本机临时客户端（10990，transport udpfec）经它下载 OVH 100MB；测完已 kill 并删除全部临时文件，未动其 sing-box/caddy/kcp-over-tcp-server 等现有服务。
- 结果：**破云 3.90–4.02 MB/s**（RTT 192ms）；**AWS 10.6–12.4 MB/s**（RTT 61ms）。
- 换算在途量：AWS 11.1×0.061≈0.68MB；破云 3.95×0.192≈0.76MB —— 都是 **1MiB cwnd 上限的 ~70%**，吞吐严格 ∝ 1/RTT。
- **结论：不是 AWS 特有的限制**；瓶颈是我们自己设的 `autoMaxCwnd = 1MiB`（BBR 把窗口顶在 cap 上）。RTT 越大天花板越低（破云 192ms → 4MB/s，AWS 61ms → 11MB/s）。
- 另一个线索：2MiB cap 实验开头 2 秒 RTT 仍 64ms 时发过 ~27k pkt/s（≈32MB/s），随后队列爆掉 RTT 4s——说明**线路 UDP 本身能跑 >20MB/s**，只是 BBR 在 cap 放开后不会稳态。
- 下一步（若继续追平 TCP）：做 RTT 自适应的 cwnd 上限——`autoCC.SetRTTStatsProvider` 里已有 rttStats，可在 smoothedRTT≈minRTT 时允许窗口缓慢涨到 2–4MiB，RTT 明显抬升（队列堆积）立即收回 1MiB，带迟滞防抖；目标 cwnd≈2×BDP（61ms 下 20MB/s≈1.2–2MB）而不触发 RTT 雪崩。

## 0.000000000 2026-12-24 深夜 3：UDP 提速深改尝试（多连接池）——结论：UDP 通道有 ~11MB/s 共享上限

**尝试**：给 xu 客户端加 `conn_num` 多连接池（transport=udpfec 且 conn_num>1 时，按流轮询分配到 N 条独立 FEC 连接，各自 cwnd/五元组；dial 失败换连接重试、启动补齐、退出关闭）。已在本地验证 2 条 UDP 端点（64079/64080）都建立。
**测量（同一时刻，10808）**：
- 单流：11.1 MB/s
- 2 路并发（2 连接）：聚合 10.64 MB/s
- 4 路并发（2 连接）：聚合 10.15 MB/s
→ 加连接/并发**完全不涨**：UDP 通道存在约 11MB/s（≈88Mbps）的**共享上限**（两端 CPU 均 ~33% 单核，非本栈瓶颈；特征符合线路/运营商 UDP QoS，TCP 主链路不受影响故 19–20MB/s）。
**已回滚**：多连接池代码（client.go、config.go 的 conn_num）已 git checkout 撤销；本机 xu.exe 重建回 v0.7.1；config 去掉 conn_num（仍 transport: udpfec）。服务端未变。
**未决**：若要进一步确认 QoS，可在 AWS 安全组放行另一个 UDP 端口（如 8443）做同法测速对比（需用户先同意改防火墙/安全组）。

## 0.00000000 2026-12-24 深夜 2：UDP 吞吐调优（结论 + 本机改 transport: udpfec）

**基线（同一时刻同文件 OVH 100MB）**：TCP 1081 ≈ **19.1–19.7 MB/s**；UDP 10808（udpfec）≈ **10.6–12.4 MB/s**（约 TCP 的 57%）；客户端 xu.exe CPU ≈ 33% 单核（非瓶颈）。

**调优实验（均无净收益，已回滚）**：
- cwnd 上限 1MiB → 2MiB：服务端 cwnd 顶 2,097,152 后 RTT 246ms→4.2s 才回落（靠丢包 1074 拉回），均速 9MB/s，更差。
- 1MiB → 4MiB：RTT 3.7s→7.7s，watchdog 判静默回退（重演旧病）。
- **1MiB 即甜点**（= v0.7.1 状态，已 git checkout 还原，auto_cc.go 未改动）。
- `cc: brutal`（服务端 down_mbps 150 / 客户端 up_mbps 20）：10.4–11.5MB/s，与 auto 持平（已还原 cc auto）。
- FEC parity 目标 0.5%→2% 只省 10% 冗余（2% 丢包 1.2x→1.1x），收益小，未改。

**体感慢的主因**：auto 模式连上后先在纯 QUIC 跑 12–16 秒（约 1.4MB/s，等丢包窗口达标才切 udpfec）；watchdog 回退后还有 15 分钟冷却期全程 QUIC（1.4MB/s）。

**变更（仅本机配置，服务端不动）**：
- `C:\Program Files\XuOne-2\xu-client.yaml`：`transport: auto` → `transport: udpfec`（锁定，跳过 QUIC 爬坡；重启任务后立即 10.85–11.78MB/s）。
- 备份：`%TEMP%\xu-ssh\xu-client.yaml.pre-locked`；回退 auto 改回一行即可。
- 代价：锁定后无 auto 的 watchdog 自动回退（如再遇 udpfec 故障需手动改回 auto）。
- 服务端 `/etc/xu/server.yaml` 仍 cc: auto + transport: auto（可接受 udpfec 客户端）；`XU_AUTO_DEBUG` 已清；client 任务动作未变（无 debug 前缀）。

## 0.0000000 2026-12-24 夜：发布 v0.7.1 + 一键脚本改用自家 Release 的 xu + git 免弹窗

- **v0.7.1**（tag 指向本提交）：发布说明 docs/releases/v0.7.1.md；xu 内置 fork = 0.7.3-xuone.1（含 cwnd 上限、FEC watchdog、socket 缓冲、流控泄漏修复）；xuone-server 主链路未改。
- `scripts/install-server.sh`：Release 下载时 xu 优先取 Xu-One 自己 Release 的 `xu-linux-<arch>.zip`（= 本仓库 xu/ fork 构建），老 Release 没该资产时才回退 ZhMim99/Xu 上游。
- `scripts/onekey-windows.bat`：同样优先从 Xu-One Release 下 `xu-windows-amd64.zip`（带 SHA256SUMS 校验），失败回退上游 Xu；本地 `C:\Users\Administrator\xuone-upgrade\onekey-windows.bat` 需同步 copy。
- **GitHub 账号选择弹窗**：Windows 凭据管理器里有两条 GitHub 凭据（`git:https://github.com` 与 `git:https://x-access-token@github.com`），GCM 每次要手动选账号。已在该仓库 `.git/config` 里：`credential.helper` 先设空值（reset 掉 global 的 manager），再 `store --file=C:/Users/Administrator/.config/xuone-git-credentials`（内容 `https://ZhMim99:<token>@github.com`，由 gh-token 写入，位于用户目录非仓库）。
- 管理注意：该凭据文件为明文 token（与 %TEMP%\xu-ssh\gh-token.txt 同级敏感），勿提交/外传。

## 0.000000 2026-12-24 深夜：udpfec 二次卡死根因 —— QUIC 连接级流控窗口泄漏（已修，用户确认"长时间拖动不再卡了"）

**现象（18:22 / 18:26 两次复现，均在切 udpfec 后一段时间）**：watchdog 不报静默（DATAGRAM echo 一直正常），但新连接 15s `deadline exceeded`。
**18:26 抓到的现场（两端 XU_AUTO_DEBUG）**：
- 客户端 18:26:42 大流量（recv 362,671）后冻结；18:26:45 起新流 WriteRequest 均成功；
- 服务端日志：`accept stream 216…` → `head ver=1 cmd=1` → `handleRW request addr="www.gstatic.com:443"` → `dial … err=<nil>` 全部成功，**但服务端 `sent` 从 362,675 起一动不动（每秒 +2 只是 echo/ACK）** → 拨号成功后写回的 2 字节 StatusOK 根本没发出；
- cwnd=1MiB、lost=0、rtt 59ms（无拥塞/丢包），echoIdle≈939ms（DATAGRAM 正常）。

**根因**：quic-go 的 `Stream.Close()` 只关发送方向（FIN），接收方向仍会把对端后续数据收进缓冲。Chrome 拖动 seek 频繁中断 SOCKS 连接 → xu 只 `Close()` 流 → 服务端还在发的视频数据没人读 → 一直占着**连接级 MAX_DATA 流控额度**（初始 16MB、自动调到上限 64MB）→ 耗尽后该连接上任何 stream 数据（含 2 字节 StatusOK）都发不出；DATAGRAM 不受流控 → echo 正常、watchdog 不报警 → 新流握手 15s 超时 → resetSession 重连（新连接窗口重置）→ "过一会儿又能通" → 循环。

**修复**（xu 0.7.3-xuone.1 第二版）：
- `internal/client/client.go`：`dial()` 把 `*quic.Stream` 包成 `tunnelStream`，`Close()` = `Stream.Close()` + `CancelRead(0)`（STOP_SENDING + `flowController.Abandon()` 归还额度)。
- `internal/server/server.go`：`handleRW` 返回后 `st.CancelRead(0)`（对称）。
- 诊断增强（`XU_AUTO_DEBUG` 门控，默认关）：client dial 事件（stream opened / WriteRequest / ReadResponse err）；server accept / head / handleRW request / dial 事件。
- 测试：`go test ./internal/client` ok；`go vet` 通过。
- 部署：AWS `/usr/local/bin/xu` sha256 前缀 `74b293a9a19fa301`（active）；本机 `C:\Program Files\XuOne-2\xu.exe` sha `fc358656465d3765`，任务 18:33:30 重启。
- 清理：本机 `XuOneUdpClient` 任务 action 已还原（去掉 `XU_AUTO_DEBUG=1` 前缀）；服务端 `systemctl unset-environment XU_AUTO_DEBUG` 并重启（18:33:40）；18:33:46 客户端自动重连，1081/10808 → 204。
- 用户验证：**"长时间拖动不再卡了"**。
- 备注：`C:\Users\Administrator\xuone-upgrade\repro` 里的复现脚本/日志可删；v0.7.0 Release 资产里的 xu 仍是旧构建，需发新 tag（如 v0.7.1）才能让"一键安装/升级"拿到修复版。

## 0.00000 2026-12-24 晚：udpfec 卡死修复（xu 0.7.3-xuone.1，已部署两端）

**现象（用户）**：FlClash 走 xu-udp（10808）看 YouTube 4K，连续拖动几秒卡死 → FlClash 短暂不通 → 过会儿恢复。
**日志**（C:\ProgramData\XuOne\logs\xu-client.log）：17:24:44 down 2.2% → 切 udpfec → ~16s 后新连接 `handshake failed ... deadline exceeded`（15s 握手超时）→ 重连回 quic → 40s 后又切 udpfec → 又超时，循环。服务端 journal 对应：switch acknowledged → 约 30s 后 client authenticated（重连）。

**复现/定位**：本机加 Python UDP 丢包中继（127.0.0.1:47999→AWS:4433，双向 10% 随机丢包）+ 两端 `XU_AUTO_DEBUG=1` 连接统计后复现：
- 失败时服务端 FEC 连接：sent=75642 / lost=54019（71%）/ RTT 1.03s→1.98s；**cwnd 从 38,400 暴涨到 4,021,292 → 8,675,380 → 12,508,572**。
- 根因：udpfec 下 FEC 修复把丢包隐藏，sing-quic 的 BBR（congestion_meta2）在 STARTUP 阶段 `cwnd += bytesAcked` 一路翻倍（quic-go 上限 20000 包 ≈ 24MB）不收敛 → in-flight 巨量排队 → RTT 秒级 → 丢包雪崩 → 新流 CONNECT 15s 超时、连接假死。

**修复**（xu/ fork → 0.7.3-xuone.1，改动已写入 THIRD_PARTY_NOTICES）：
1. `internal/transport/auto_cc.go`：`autoMaxCwnd = 1MiB` 给自动拥塞控制加 cwnd 上限。
2. `internal/client/auto.go` + `client.go`：切 udpfec 后起 DATAGRAM echo watchdog（1s 探一次；连续 8s 无回显判死）→ `resetSession` 回 QUIC 并设 `fecBlockUntil = now + 15min`（冷却期内 monitor 不再升级 udpfec，避免"重连→又切→又死"）。
3. socket 缓冲：`transport.DialFEC`、`transport.ListenAuto`、`fecconn.Wrap` 设 4MiB 收发缓冲（quic-go 只对实现 syscall.Conn 的 PacketConn 自动放大，fecconn 包装走 basicConn 不会放大；Windows 默认 64KB）。
4. `XU_AUTO_DEBUG=1` gated 统计日志（client watchFEC 每秒 / server handleAutoConn 每秒）；生产未设该 env。
5. 版本：`xu 0.7.3-xuone.1`。
- **阈值 autoRiseLoss 保持 0.02**：曾试 8%，实测本线路 QUIC≈1.4MB/s、udpfec≈3–4.66MB/s，FEC 收益很大，不能关；已改回。
- 测试：`go test ./internal/transport ./internal/fecconn ./internal/client` 全部 ok。

**验证**：中继 10% 丢包循环：修复前 3 次中 2 次静默（cwnd 爆），加 2MiB cap 后 1 次成功 1 次仍静默但服务端 cwnd 被压住（2,064,337），RTT 一路涨到 8s 判断为 Python 中继自身瓶颈（单线程 + 默认 UDP 缓冲）。最终 1MiB 版本已部署，生产烟测：1081→204、10808→204。
- 部署：AWS `/usr/local/bin/xu` = 0.7.3-xuone.1（sha256 前缀 c5420ccb4747121f），xu.service active，`systemctl unset-environment XU_AUTO_DEBUG` 已清；本机 `C:\Program Files\XuOne-2\xu.exe` = 0.7.3-xuone.1（63E3F46D…），任务 XuOneUdpClient 已重启。
- 未动：xu-one TCP 主链路（xuone-server 仍 v0.7.0）、端口/防火墙。
- **未发新 Release**：v0.7.0 release 资产里的 xu 仍是旧构建（未带本修复）；`install-server.sh` 目前仍从 ZhMim99/Xu 上游 release 取 xu（上游未修）。要"一键安装/升级"拿到修复版需打新 tag（如 v0.7.1）重发。复现用临时文件在 `C:\Users\Administrator\xuone-upgrade\repro`（可删）。

## 0.000 旧 v0.4 客户端清理 + FlClash 节点整理（2026-12-24，用户确认"要"）

- 旧 v0.4 客户端已彻底移除：停用并删除计划任务 `XuOneClient`；结束 `C:\Program Files\XuOne\xuone-client.exe` 进程；停止并删除 WinDivert 内核驱动服务（`sc stop WinDivert`，随后服务自动消失）；删除 `C:\Program Files\XuOne` 目录。现在只剩两个任务：`XuOneClient2`（TCP）+ `XuOneUdpClient`（UDP）。
- FlClash（com.follow.clash, v0.9.6）active profile `profiles\388840275826446336.yaml`（UI 名 2026-12.yaml）修改：
  - 删除 4 个旧节点：`🇸🇬 xu-quic-aws`(10809，无监听)、`🇸🇬 xu-quic-sglite`(10808 旧)、`Xu-sglite-v6`(1080，随旧客户端失效)、`Xu-aws-v6`(1081)；
  - 新增 2 个节点：`xu-one-tcp` → 127.0.0.1:1081 (socks5, udp:false)、`xu-udp` → 127.0.0.1:10808 (socks5, udp:false)；
  - 🚀 节点选择组内的 4 个旧引用替换为 `xu-one-tcp` / `xu-udp`（其余 3 个组本就不引用这 4 个节点）。
  - 改后 YAML 解析通过；在 FlClash 配置页点 2026-11.yaml 再点回 2026-12.yaml 触发重载（未关闭 FlClash）；`config.yaml` 已重新生成（522,403 bytes，17:22:15），35 个代理（原 37），只剩新节点名；🚀 节点选择当前仍是 🇲🇾 aws-MY-V6-anytls；经 7890 出口 204 正常。
  - 备份：`C:\Users\Administrator\xuone-upgrade\flclash-backup\profile-388840275826446336.yaml.20261224-1722.bak`、`config.yaml.20261224-1722.bak`。

## 0.00 v0.7.0 已发布 + 双端已升级（2026-12-24）

### GitHub
- 授权后已推送：`github/main` 由 bfa1912（v0.4.0）更新至 v0.7.0 系列（合并 Xu、双协议脚本、修复 + 本 HANDOFF 提交）；tag `v0.7.0`。
- Release 资产（11 个）：`xuone-server-linux-{amd64,arm64}`、`xuone-client-windows-amd64.exe`、`XuOne-client-windows-amd64.zip`、`xu-linux-{amd64,arm64}.zip`、`xu-windows-amd64.zip`、`SHA256SUMS.txt`、LICENSE*、THIRD_PARTY_NOTICES.md。
- Actions：`release` 工作流（tag push 触发）成功。**注意**：首次 tag 打在 9817973 上，其后 main 上修了 4 个脚本 bug；为让 zip 内 bat 也是修好的版本，删除了原 v0.7.0 release/tag 并在最新 main 上重新打 tag 重发（最终 tag `v0.7.0` = `a51f3f5`，release id 495876672）。

### AWS 服务端（已升级，双协议）
- 二进制：`/usr/local/bin/xuone-server` = **v0.7.0**（core kcp-over-tcp v1.6.1），`/usr/local/bin/xu` = **0.7.2**。
- 配置：`/etc/xu-one/kcp.yaml` **未改动**（原 PSK、listen `[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]:4000` 保留）；`/etc/xu/server.yaml` 重新生成（listen `[::]:4433`、**新 PSK**、cc=auto、transport=auto）。
- systemd：`xu-one.service`、`xu.service`、`xu-one-firewall.service` 均 enabled+active；**旧 drop-in 目录 `xu-one.service.d`（kco.conf/diag.conf）与 `xu.service.d` 已删除**（新 unit 已包含 AF_PACKET 与 kcp.yaml ExecStart）；`xu.service` 旧 unit 里的 443/20000/30000→4433 iptables 端口跳转钩子（/etc/xu/ports.sh）未沿用。
- 清理（旧的不要了）：/usr/local/bin 旧 kcp-over-tcp*、xuone-server 全部旧备份、xuone-keygen、rollback 脚本；/etc/xu-one 的 v0.4 config.json/cert/keygen/bundle/备份；/etc/xu 的 ports.sh、extra_ports、server.yaml.bak.*；/tmp 旧测试文件；/root/xu-pre-v070 快照。
- 客户端配置包：`/etc/xu-one/client-bundle/{kcp.yaml,xu-client.yaml,README.txt}`（600）。
- 坑：AWS 的 `/tmp` 是 222MB tmpfs，之前被 /tmp/xu-repro 等旧测试文件占满导致安装下载失败（curl 23），清空后正常。DNS/GitHub API 匿名限流（原 latest_ver 用 api.github.com）已改用 /releases/latest 重定向解析。

### Windows 本地（已升级，双协议）
- `C:\Program Files\XuOne-2` 现在只有：`xuone-client.exe` v0.7.0（11,566,080）、`xu.exe` 0.7.2（11,099,648）、`kcp.yaml`、`xu-client.yaml`、`xu-one-clash-nodes.yaml`。旧 exe 备份、config.json、WinDivert、node.json、backup 目录等已全部删除。
- 计划任务：`XuOneClient2`（TCP，SYSTEM，AtStartup）、`XuOneUdpClient`（UDP，SYSTEM，AtStartup，cmd 重定向日志 `C:\ProgramData\XuOne\logs\xu-client.log`，启动时 >10MB 轮转）。二者均 Running。
- 验证：1081 → HTTP 204（0.18s）；10808 → HTTP 204（0.23s，xu 日志 authenticated / transport=quic）。
- 本机的一键安装位置：`C:\Users\Administrator\xuone-upgrade\onekey-windows.bat` + `client-configs\`（含 PSK 的两份 yaml，勿外传/勿提交）。
- **未动**：旧 v0.4 客户端（计划任务 `XuOneClient` → `C:\Program Files\XuOne`，连 `[2407:d840:21:114:514::60]:4000`，即 FlClash 的 Xu-sglite-v6 节点，属 SGLite 相关）；FlClash 配置未改（其 10808 节点名为 xu-quic-sglite、1081 为 Xu-aws-v6、10809 为 xu-quic-aws）。要清理旧 v0.4 客户端/改 FlClash 节点需用户确认。

### 部署中发现并已修复的脚本 bug（均在 main）
1. install-server.sh `latest_ver`：改用 github releases/latest 302 重定向解析（API 仅回退）。
2. onekey-windows.bat `Download`：先走系统代理（本机 HTTPS_PROXY=127.0.0.1:7890），失败再 `--noproxy *` 直连。
3. onekey-windows.bat：用 .NET SHA256 代替 `Get-FileHash`（本机 PSModulePath 混入 codex runtime 时该 cmdlet 缺失）。
4. onekey-windows.bat：TCP 烟测条件加括号（PowerShell 中逗号优先级高于 -and，原写法把 TCP 项折叠成了布尔）。
5. 约定：.bat 必须 CRLF 且 bat 头部仅 ASCII（否则 cmd 用 chcp 65001 时会错位解析）；.sh 必须 LF（.gitattributes 已固定）。

## 0.0 第二轮（2026-12-24）：合并 Xu UDP + 双协议一键脚本（仅仓库改动，未部署）

- **合并**：作者自有 UDP 项目 [Xu](https://github.com/ZhMim99/Xu) v0.7.2 原样复制到 `xu/`（嵌套 Go 模块，模块名 `xu` 不改，零代码改动，便于日后同步上游）。根模块不 import 它；`xu` 单独编译 `xu` 二进制（client/server 子命令）。
  - 许可：Xu 自有代码 MIT（`xu/LICENSE`）；二进制链接 sagernet/sing、sing-quic（GPL-3.0+）→ 二进制整体 GPL-3.0+，与仓库 AGPL-3.0 兼容。已更新 `THIRD_PARTY_NOTICES.md`。
  - 两条数据面并行独立：TCP 主链路（kco 引擎，1081）不动；UDP 新通道默认 10808。**未改动当前线上两端任何部署/配置/服务**。
- **新脚本**（旧 v0.4 脚本已备份到 `scripts/legacy/`）：
  - `scripts/install-server.sh`（重写）：全新服务器一键装双协议。默认先取 GitHub Release，失败自动回退 git clone + 源码编译（自动装 Go 1.27.5）；也支持 `--binary-dir`（scp 预编译）与 `--source [DIR]`。生成 `/etc/xu-one/kcp.yaml` + `/etc/xu/server.yaml`（各自随机 PSK），注册 xu-one / xu / xu-one-firewall（RST 抑制）三个 systemd 单元，xu-one 带 AF_PACKET；本机 ufw/firewalld/nft 存在才放行 TCP 4000 + UDP 4433；云安全组需手动放行。客户端配置包输出 `/etc/xu-one/client-bundle/`（kcp.yaml + xu-client.yaml + README，600）。升级重跑保留 PSK/端口，旧二进制备份 `.bak.<ts>`。子命令 status/bundle/uninstall [--purge]。
  - `scripts/onekey-windows.bat`（重写，自包含 bat+内嵌 PS1）：双击自动提权；优先本地包（同目录/update\），否则下载两仓库最新 Release（Xu 包 SHA256 校验）；配置从 `client-configs\` 安装；旧文件备份 `XuOne-2\backup\<ts>\`；TCP 复用任务 XuOneClient2，UDP 新建 XuOneUdpClient（SYSTEM、开机自启、崩溃 1 分钟重启、日志 xu-client.log 启动时 >10MB 轮转）；生成 FlClash 节点片段（不动 FlClash）；Npcap 缺失只影响 TCP；参数 -DryRun/-LocalOnly/-NoSmoke。
  - `.github/workflows/release.yml`（重写，旧版备份 legacy/release.v0.4.yml）：tag v* 触发，产出 xuone-server-linux-{amd64,arm64}、xuone-client-windows-amd64.exe、XuOne-client-windows-amd64.zip、xu-linux-{amd64,arm64}.zip、xu-windows-amd64.zip、SHA256SUMS.txt；不再打包 WinDivert/keygen。**仅在推送 tag 后才会生效，尚未推送。**
- **本地验证**：根模块与 xu 模块 `go build ./...` 均通过；xu 单测（auth/config/proto/fec -short）通过；install-server.sh `bash -n` 通过；bat PS 载荷 Parser 无错误、`-DryRun -LocalOnly` 实测通过；release.yml YAML 解析通过。
- **本地构建产物**（dist/，未提交）：xu-windows-amd64.exe SHA256 前缀 7BF7035A3A79120C、xu-linux-amd64 81F1A843A28F5811、xu-linux-arm64 8F2FB2F0559397E8（xu version 0.7.2）。
- **待用户确认**：
  1. 是否推送合并后的代码到 GitHub（main 或新分支）并发布 Release —— 这是"全新服务器联网一键"与"bat 在线升级"的前提；当前 v0.6.x 与本次合并都只在本地。
  2. 全新服务器到位后实测一键安装（当前 AWS 未动，不应在其上加装 UDP 除非用户明确要求）。
  3. 本机 XuOneClient（旧 v0.4，1080）与 XuOneClient2 并存，未动；是否停用旧任务由用户决定。

## 0. 当前实际部署：v0.6.1（直接移植 kcp-over-tcp v1.6.1）

- 源码分支：`port-kcp-over-tcp`；核心改动：
  - `internal/kco/`：移植自 kcp-over-tcp v1.6.1 的 FakeTCP/rawlink/KCP brutal/stripe/TLS camouflage/smux/SOCKS5 引擎；
  - `internal/kcoapp/`：上游 `cmd/kcp-over-tcp` 改为可导入的 `Run` 库；
  - `internal/kco/kcpgo/`：kcp-over-tcp 的 `kcp-go` fork（原 v5.7.12，模块路径改为本仓库内部路径）；旧 `third_party/kcp-go` 保留给 legacy v0.4/v0.5 代码；
  - `cmd/xuone-client` / `cmd/xuone-server`：薄封装，保持 `-config` 兼容并默认以对应角色启动；
  - `go.mod`：Go 1.27.5，增加 gopacket、juju/ratelimit、yaml.v3 等上游依赖。
- 许可证：整体改为 **AGPL-3.0**（`LICENSE`），原自写部分 MIT 声明保留在 `LICENSE-Xu-One-MIT`；`THIRD_PARTY_NOTICES.md` 记录 kcp-over-tcp 来源、版本和修改。
- 当前二进制：
  - 本地 `C:\Program Files\XuOne-2\xuone-client.exe` = `dist\xuone-client-v0.6.1.exe`，11,565,568 bytes，SHA-256 `20F51C7A2D79AA47686337101B4496974A53BB640D0EECB28D378CA2B3754EA0`；`--version` 输出 `xuone-client v0.6.1 (core kcp-over-tcp v1.6.1)`。
  - AWS `/usr/local/bin/xuone-server` = `dist\xuone-server-v0.6.1-linux-amd64`，11,337,888 bytes，SHA-256 `4DF9FB54367727F96EDF15329110EF9A60E8A4DEDC72A0867E85B90436AA3668`；`--version` 输出 `xuone-server v0.6.1 (core kcp-over-tcp v1.6.1)`。
- 当前公开配置（PSK 不记录）：
  - AWS `/etc/xu-one/kcp.yaml`：`mode=server`、`listen_addr=[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]:4000`、`cipher=aes-128-gcm`、`share_port=false`、`tls.enabled=true`（`server_names=[www.microsoft.com]`）、`kcp.mode=brutal`、`mtu=1350`、`sndwnd=4096`、`rcvwnd=4096`、`bandwidth_mbps=300`、`max_bandwidth_mbps=300`、**`auto_tune=true`**、`auto_fec=false`、`data_shards=0/parity_shards=0`、`brutal_max_loss=0.50`、`brutal_burst_kb=48`。
  - 本地 `C:\Program Files\XuOne-2\kcp.yaml`：`mode=client`、`server_addr=[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db]:4000`、`socks5.listen=127.0.0.1:1081`、`conn_num=1`、`stripe_conns=auto`、`auto_tune=true`，其余 KCP/TLS 参数与服务端一致。
  - AWS systemd drop-in `/etc/systemd/system/xu-one.service.d/kco.conf`：覆盖 `ExecStart=/usr/local/bin/xuone-server -config /etc/xu-one/kcp.yaml`（默认 30 秒 stats），并把 `RestrictAddressFamilies` 增加 `AF_PACKET`（纯 Go Linux AF_PACKET 后端需要）；`--auto-firewall=false` 由 wrapper 默认传入，未改端口/防火墙规则。
  - 本地计划任务 `XuOneClient2` ACTION：`C:\Program Files\XuOne-2\xuone-client.exe -config "C:\Program Files\XuOne-2\kcp.yaml"`，SYSTEM、开机启动、无黑窗；当前端口 1081，Npcap 为运行时依赖。
  - v0.6.1 客户端改进：日志写入 `C:\ProgramData\XuOne\logs\client.log`（>10 MB 轮转为 `.log.1`，可用 `XUONE_LOG_FILE` 覆盖）；Windows RST 抑制规则改名为 `xuone-in` / `xuone-out`，避免与 kcp-over-tcp 的 `kcp-over-tcp-in/out` 相互覆盖。
- 验证：
  - SSH 启动日志：`Fake-TCP KCP server ready on [...]:4000 (cipher=aes-128-gcm tls=true kcp=brutal mtu=1350 fec=0/0)`，`systemctl is-active xu-one = active`。
  - 本地日志：`SOCKS5 listening on 127.0.0.1:1081 (... kcp=brutal mtu=1350 fec=0/0 conns=1)`；`netsh` 确认 `xuone-in`/`xuone-out` 规则存在；SOCKS5 204 约 0.30s。
- 本轮调参数据（AWS 本机回环 `/live`，curl 限时，5 秒 stats 区间；短测有波动）：
  - 固定 300 Mbps、`auto_tune=false`：15s 得 **25.80 MB/s**；峰值区间 `out=116723 retrans=15953 (13.7%) fast=12788 lost=3165 (2.7%)`；第一次 15s 为 26.22 MB/s、约 19% 重传。
  - 固定 260 Mbps：15s 得 22.94 MB/s；重传约 0.5%、lost 0–2/区间。
  - 固定 280 Mbps：15s 得 23.50 MB/s；重传约 0.6%、lost 0–2/区间。
  - 固定 290 Mbps：15s 得 21.45 MB/s（短测波动）。
  - 客户端单独 `ack_nodelay=true`（300 Mbps 固定）：15s 得 23.85 MB/s；重传约 12%，未采用。
  - **`auto_tune=true`、300 Mbps**（当前）：20s 得 **25.08 MB/s**；峰值区间 `out=105378 retrans=5006 (4.8%) fast=3908 lost=1098 (1.0%)`；服务端 `[auto-tune] target=300->294 Mbps srtt=62ms deliv=270Mbps loss=0.1%`。在速度基本不降的情况下把重传从约 14% 降到约 5%，因此选它作为生产配置。
  - 公网 OVH 100 MB 烟测 v0.6.1：HTTP 200，约 16.9 MB/s（受公网路径影响，仅作参考）。
- 本次备份：
  - 本地：`C:\Program Files\XuOne-2\xuone-client.v0.6.0-port1.bak.exe`、`C:\Program Files\XuOne-2\xuone-client.v0.4.1prod.bak.exe`、`config.v0.4.2-experience.bak.json`、`kcp.v0.6.1.bak.yaml`；旧 `config.json` 仍在同目录。
  - AWS：`/usr/local/bin/xuone-server.v0.6.0-port1.bak`、`/usr/local/bin/xuone-server.v0.4.2-experience.bak`、`/etc/xu-one/kcp.v0.6.1-pre.bak.yaml`、`/etc/xu-one/config.v0.4.2-experience.bak.json`。
- 回退到 v0.6.0-port1（保留 kcp-over-tcp 引擎，只退回上一版封装/配置）：
  - AWS：`install -m 0755 /usr/local/bin/xuone-server.v0.6.0-port1.bak /usr/local/bin/xuone-server && cp -a /etc/xu-one/kcp.v0.6.1-pre.bak.yaml /etc/xu-one/kcp.yaml && systemctl restart xu-one && systemctl is-active xu-one`
  - 本地：`Copy-Item "C:\Program Files\XuOne-2\xuone-client.v0.6.0-port1.bak.exe" "C:\Program Files\XuOne-2\xuone-client.exe" -Force; Copy-Item "C:\Program Files\XuOne-2\kcp.v0.6.1.bak.yaml" "C:\Program Files\XuOne-2\kcp.yaml" -Force; schtasks /End /TN XuOneClient2; schtasks /Run /TN XuOneClient2`
- 回退到旧自研 v0.4.1prod + v0.4.2 配置：
  - AWS：`install -m 0755 /usr/local/bin/xuone-server.v0.4.2-experience.bak /usr/local/bin/xuone-server && rm -f /etc/systemd/system/xu-one.service.d/kco.conf && systemctl daemon-reload && systemctl restart xu-one && systemctl is-active xu-one`
  - 本地：`Copy-Item "C:\Program Files\XuOne-2\xuone-client.v0.4.1prod.bak.exe" "C:\Program Files\XuOne-2\xuone-client.exe" -Force; Copy-Item "C:\Program Files\XuOne-2\config.v0.4.2-experience.bak.json" "C:\Program Files\XuOne-2\config.json" -Force; schtasks /End /TN XuOneClient2; schtasks /Run /TN XuOneClient2`
- 注意：旧 `xuone-keygen`、证书 pin、WinDivert、`config.json` 属 legacy 路径，不用于 v0.6；Npcap 是当前 Windows 客户端必需运行时。旧 `kcp-over-tcp-in/out` 防火墙规则仍在系统中（未删除，内容与新的 `xuone-in/out` 类似）；新客户端只用 `xuone-in/out`。

## 0.1 历史：v0.4.2-experience 参数对齐档（配置档）

> 本节是线上实际状态；下方 v0.5.0-test1 章节是历史测试版记录，已不在线上运行。

- 二进制仍为 `v0.4.1prod`（客户端/服务端均 `--version` 输出 `xuone-client dev` / `xuone-server dev`），本次只改两端配置，不改代码。
- AWS 服务端 `/etc/xu-one/config.json` 公开关键项：
  - `port=4000`、`mtu=1350`、`kcp_window=4096`、`kcp_send_window=4096`、`fec_data=10`、`fec_parity=0`、`auto_fec=false`、`tx_rate_kbps=300000`、`max_sessions=64`。
  - 不启用 `inflight_budget*` 和 `post_limiter_catchup_ms`。
  - 启动日志已确认：`fec=1/0 kcp_send=4096 kcp_recv=4096 mtu=1350 ... tx_rate=300000kbps`。
- 本地客户端 `C:\Program Files\XuOne-2\config.json` 公开关键项：
  - `mtu=1350`、`kcp_window=4096`、`kcp_send_window=4096`、`fec_data=10`、`fec_parity=0`、`tx_rate_kbps=0`、`socks_listen=127.0.0.1:1081`。
- 本地客户端由计划任务 `XuOneClient2`（SYSTEM、开机启动、无窗口）运行；当前 `Running`，PID 1884，监听 `127.0.0.1:1081`。不要再直接双击客户端 exe，以免出现 cmd 窗口和多实例。
  - 停止：`schtasks /End /TN XuOneClient2`
  - 启动：`schtasks /Run /TN XuOneClient2`
- 本次备份：
  - 本地配置：`C:\Program Files\XuOne-2\config.v0.4.1prod.bak.json`
  - 本地二进制：`C:\Program Files\XuOne-2\xuone-client.v0.4.1prod.bak.exe`
  - AWS 配置：`/etc/xu-one/config.v0.4.2-experience.pre.bak.json`
  - AWS 二进制：`/usr/local/bin/xuone-server.v0.4.1prod.bak2`
- 回退到本次改动前（v0.4.1prod 的 MTU 1200 / 客户端发送窗口 1536 / 服务端发送窗口 3072）：
  - 本地：`Copy-Item "C:\Program Files\XuOne-2\config.v0.4.1prod.bak.json" "C:\Program Files\XuOne-2\config.json" -Force; schtasks /End /TN XuOneClient2; schtasks /Run /TN XuOneClient2`
  - AWS：`cp -a /etc/xu-one/config.v0.4.2-experience.pre.bak.json /etc/xu-one/config.json && systemctl restart xu-one && systemctl is-active xu-one`
- 烟测（经 SOCKS5 127.0.0.1:1081，公网源，不是 AWS 本机源）：
  - `https://www.gstatic.com/generate_204`：HTTP 204，0.219s。
  - Cloudflare 50 MB：HTTP 200，2.201s，约 **22.7 MB/s**。
  - OVH 100 MB：HTTP 200，5.910s，约 **17.7 MB/s**。
  - 期间 AWS 日志：`rx_dropped=0`、`tx_err=0`，KCP `retrans=346` / 约 12.2 万发送段（约 0.28%）、`lost=12`；只是短烟测，不能替代用户实际浏览/直播体感。

## 0.2 历史：v0.5.0-test1 测试版（2026-12-24，已不在线上）

- 构建来源：源码与 `8bab439` 一致（仅额外包含 HANDOFF 文档提交）；未新增性能代码改动。
- 版本号：客户端/服务端均为 `v0.5.0-test1`（`--version` 可查）。
- 配置：`inflight_budget=true`、`inflight_budget_alpha=0.95`、`inflight_idle_window=32`、`post_limiter_catchup_ms=0`（补发关闭）；其余参数与第 1 节一致，端口仍为 4000。
- 构建命令：
  - Windows 客户端：`GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=v0.5.0-test1" -o dist\xuone-client-v0.5.0-test1.exe .\cmd\xuone-client`
  - Linux 服务端：`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=v0.5.0-test1" -o dist/xuone-server-v0.5.0-test1-linux-amd64 ./cmd/xuone-server`
- 二进制：
  - 客户端：`C:\Program Files\XuOne-2\xuone-client.exe`，8,066,560 bytes，SHA-256 `946ab203ebb8586b4f2c264258ef232b5907d52820f7f6fa4c9491f0a29518be`
  - 服务端（AWS）：`/usr/local/bin/xuone-server`，8,609,976 bytes，SHA-256 `ea57ceb108fd8fab0c88e97659676662f13d6ff3e7d330f10851b13a7eb4ee69`
- 旧版备份（AWS）：
  - `/usr/local/bin/xuone-server.pre-v0.5.0-test1.bak`（上一版 stage6 诊断版，12,441,875 bytes，SHA-256 `95921d433438fc5433feef77881a7b1ab206a38e868ad1a2f040e71d07c2dd39`）
  - `/etc/xu-one/config.pre-v0.5.0-test1.bak.json`
- 一步回退：
  - AWS 服务端：`ssh -6 -p 51557 root@[2406:da10:843f:9f01:bc57:edfe:3ee8:e7db] "/usr/local/bin/rollback-xuone-v0.5.0-test1.sh"`
  - 脚本内容：恢复 `/usr/local/bin/xuone-server.pre-v0.5.0-test1.bak` 和配置备份，`systemctl daemon-reload && systemctl restart xu-one` 并检查 active。
  - 本地客户端回退：`Copy-Item "C:\Program Files\XuOne-2\xuone-client.pre-v0.5.0-test1.bak.exe" "C:\Program Files\XuOne-2\xuone-client.exe" -Force`
- 本次只做连通和单流短测：
  - `xuone-client v0.5.0-test1` 启动成功，进程正常；通过 SOCKS5 `127.0.0.1:1081` 访问 `https://www.gstatic.com/generate_204` 返回 **204**（0.233s）。
  - 单流短测：`https://proof.ovh.net/files/100Mb.dat`（经 SOCKS5，15s 上限）：**104,857,600 bytes / 7.476s = 14.03 MB/s**（HTTP 200）。只测一次，未做长测；该结果包含公网 OVH 路径影响，不能直接等同于 AWS 直连源测速。
- 未改动：端口（仍 4000）、防火墙/iptables、其他协议、SGLite；临时源服务保持停止，18080 不监听。
- `FlClash` 保持运行未关闭；本地客户端当前使用 v0.5.0-test1 并已启动。

## 1. 当前代码与配置

- 项目目录：`E:\ai\Xu-one\Xu-One`
- 代码基线提交：`8bab439`（`baseline: inflight budget idle=32, diagnostics, post-limiter catchup disabled by default`）
- 本文件提交：在此提交之上的 HANDOFF 提交，具体哈希见 `git log -1`。
- 仓库状态：本地 git 仓库，无远端推送；工作区干净。
- 关键代码改动（均已包含在 `8bab439`）：
  - `internal/tunnel/inflight_budget.go`：按需 inflight budget，`idle_window` 默认 32；`server.go`/`diag_http.go` 接线与诊断。
  - `internal/faketcp/limiter.go`：保留可选 catch-up 限速器实现；默认关闭。
  - `internal/tunnel/rate_limit.go`：post limiter 读取 `post_limiter_catchup_ms`，默认 0；**已移除 `XU_TEST_CATCHUP_MS` 环境变量开关**。
  - `internal/faketcp/conn.go`：已撤销 214 包客户端上限和按包长优先队列；保留 pqueue 统计。
  - 诊断字段：pqueue 深度/等待/阻塞、KCP 重传分类、两端包数、limiter 放行/等待/CatchupBytes、预算快照等。

### 服务端配置（AWS `/etc/xu-one/config.json`，不含密钥）

```json
{
  "port": 4000,
  "tx_rate_kbps": 300000,
  "kcp_send_window": 3072,
  "kcp_window": 4096,
  "mtu": 1200,
  "fec_data": 10,
  "fec_parity": 0,
  "auto_fec": false,
  "max_sessions": 64,
  "inflight_budget": true,
  "inflight_budget_alpha": 0.95,
  "inflight_budget_global": 4096,
  "inflight_idle_window": 32,
  "post_limiter_catchup_ms": 0
}
```

服务端 drop-in：`/etc/systemd/system/xu-one.service.d/diag.conf`

```ini
[Service]
Environment=XU_DIAG_HTTP=127.0.0.1:19090
```

### 本地客户端配置

- 目录：`C:\Program Files\XuOne-2`
- `config.json` 关键公开项：server 端口 4000；`mtu=1200`、`kcp_window=4096`、`kcp_send_window=1536`、`fec_parity=0`、`tx_rate_kbps=0`；SOCKS `127.0.0.1:1081`。
- 当前 `xuone-client.exe` 为 v0.5.0-test1 测试版（8,066,560 bytes，来源 `dist\xuone-client-v0.5.0-test1.exe`），当前已启动。
- 本地客户端备份（同目录）：
  - `/v0.5.0-test1` 回退：`xuone-client.pre-v0.5.0-test1.bak.exe`（上一诊断版，11,560,448 bytes）
  - 历史备份：`xuone-client.stage2prod.bak.exe` / `xuone-client.stage2prod.bak2.exe`、`xuone-client.preackfix.bak.exe`、`xuone-client.prechunkfix.bak.exe`、`xuone-client.prepreshaper.bak.exe`、`xuone-client.prev.exe`、`xuone-client.v033.bak.exe`、`xuone-client.v040.bak.exe`
- 本地 `FlClash` / `FlClashCore` / `clash-verge-service` 一直运行，未关闭；测试期间未修改其配置。
- 计划任务 `XuOneClient2` 当前为停止/Ready 状态；本地诊断 `xuone-client` 测试进程已停止。

## 2. AWS 部署、备份与回退

- 当前服务：`xu-one.service` active。
- 当前部署二进制：`/usr/local/bin/xuone-server`（v0.5.0-test1）
  - 来源：`dist/xuone-server-v0.5.0-test1-linux-amd64`（AWS 临时上传路径 `/tmp/xuone-server-v0.5.0-test1-linux-amd64`）
  - 大小：8,609,976 bytes
  - SHA-256：`ea57ceb108fd8fab0c88e97659676662f13d6ff3e7d330f10851b13a7eb4ee69`
  - 对应代码：`8bab439`
- 上一版（stage6 诊断版）现为回退备份 `/usr/local/bin/xuone-server.pre-v0.5.0-test1.bak`，12,441,875 bytes。
- 主要 AWS 备份：
  - 生产二进制：`/usr/local/bin/xuone-server.v041prod.bak`
  - 生产配置：`/etc/xu-one/config.v041prod.bak.json`
  - 上一诊断版二进制：`/usr/local/bin/xuone-server.stage5diag.bak`
  - 其他历史备份：`/usr/local/bin/xuone-server.v033-prev.bak`、`.v033.bak`、`.v034.bak`
- 回退命令（需要回退时再执行）：

```bash
systemctl stop xu-one
cp -a /usr/local/bin/xuone-server.v041prod.bak /usr/local/bin/xuone-server
cp -a /etc/xu-one/config.v041prod.bak.json /etc/xu-one/config.json
# 若要求完全恢复生产且不需诊断接口，再移除下面的 diag 文件：
# rm -f /etc/systemd/system/xu-one.service.d/diag.conf
systemctl daemon-reload
systemctl restart xu-one
systemctl is-active xu-one
```

- 回退到“上一诊断版”（保留预算/诊断、但回到 catch-up 前构建）可只把 `/usr/local/bin/xuone-server.stage5diag.bak` 覆盖回 `/usr/local/bin/xuone-server` 并重启。
- 临时源服务 `xu-source-srv`（原监听 `:18080`）已停止，二进制 `/tmp/xu-source-srv` 已删除；本地 18080 端口不再监听。源服务源码在 `%TEMP%\xu-ssh\sourcesrv\main.go`，需要复测时重新编译上传即可。
- 当前 AWS 宿主机 iptables 含端口 4000 的 FakeTCP RST 丢弃规则：

```text
-A OUTPUT -p tcp -m tcp --sport 4000 --tcp-flags RST RST -j DROP
```

## 3. 诊断结果文件与备份

- 测试脚本与日志：`C:\Users\Administrator\AppData\Local\Temp\xu-ssh\`
  - 基础：`aws_bench.py`
  - 预算/单轮：`stage4_budget.py`
  - 掉速排查：`stage7_lib.py`、`diag-results-stage7.json`
  - 最近 catch-up 对照：`stage6_catchup_ab.py`、`diag-results-catchup-ab.json`
- 诊断 JSON 固定备份目录（项目外）：
  `E:\ai\Xu-one-backups\2026-12-24\diag-json\`
  - 已复制 `diag-results-*.json` 共 35 个文件（约 1.76 MB）。
- 整个项目打包备份：
  `E:\ai\Xu-one-backups\2026-12-24\Xu-One-2026-12-24.zip`（含 `.git`；交付时以实际文件为准）。

## 4. 已实测数据

### 4.1 最新掉速排查（2026-12-24，300000 kbps，单流 30 秒）

所有组空闲 ping 均在 66–67 ms、0% 丢包；`FlClash` 状态全程一致（未关闭）。

| 阶段 | 时间 | 速度 MB/s | 载荷 MB | 本机网卡总接收 MB | 重传率 | SRTT ms | 空闲 ping 前/后 |
|---|---|---:|---:|---:|---:|---|---|
| initial-t1 | 12:43:51 | **25.53** | 765.82 | 870.78 | 0.062% | 61,69,72,73（max 73） | 67 / 67 |
| initial-t2 | 12:45:08 | 22.26 | 667.88 | 767.56 | 1.042% | 66,323,383,423（max 760） | 66.5 / 66.75 |
| initial-t3 | 12:46:08 | **6.12** | 183.70 | 238.81 | **11.505%** | 443,488,829,833（max 1114） | 66.75 / 67 |
| 重启本机客户端后 | 12:47:15 | **7.07** | 212.01 | 272.61 | 10.876% | 338～1017（max 1052） | 67 / 66.75 |
| 重启 AWS xu-one 后 | 12:48:49 | **10.21** | 306.32 | 374.85 | 6.741% | 413,450,483,1129（max 1161） | 67 / 66.75 |
| 退化期 Xu-One 复测 | 12:53:06 | **13.50** | 404.98 | 482.28 | 4.388% | 252,276,475,540（max 1122） | 66.75 / 67 |

### 4.2 退化期间直连与 filefox 对比（相邻时段）

| 实现 | 时间 | 速度 MB/s | 载荷 MB | 本机网卡总接收 MB | 发送 MB | 备注 |
|---|---|---:|---:|---:|---:|---|
| 直连（SSH 端口 51557 读同一远程源流） | 12:51:55 | **26.87** | 806.22 | 852.43 | 43.70 | 18080 本地 IPv4/IPv6 均连接超时；改用已放行 SSH 端口做直连流对比 |
| filefox（本机 kcp-over-tcp-client，10817） | 12:51:03 | **18.38** | 551.29 | 895.75 | 21.94 | 测试时启动已有计划任务，测完已停止 |
| Xu-One（退化期复测） | 12:53:06 | **13.50** | 404.98 | 482.28 | 1.75 | 重传 4.39%，SRTT max 1122ms |

### 4.3 此前关键对照（均保存在诊断 JSON 中）

- alpha=0.95、idle_window=32、回退 214 包上限后（`diag-results-step2-revcap.json`）：
  - 单流 **25.61 MB/s，重传 0.44%**
  - 8 并发 **22.75 MB/s，重传 2.13%**（历史调优版 filefox 8 并发约 31.24 MB/s，多并发 95% 目标仍未达到）
- post limiter 8ms catch-up 交替 3 轮（`diag-results-catchup-ab.json`，12 组）：
  - 第 1 轮（正常窗口）：关 单流 25.45 / 8并发 17.14，开 单流 25.25 / 8并发 21.10 MB/s；
  - 第 2、3 轮所有组合均退化到单流约 8.7–8.9、8并发约 3.4–3.8 MB/s，重传 7%–26%，与开关无关；
  - catch-up 开启时 post limiter 几乎不再睡眠（单流 2–564 次/30s，累计约 2–60ms），说明 post limiter 在单流下不是瓶颈，限制主要来自 pre-shaper、KCP 窗口/发送队列。
- kcp-go v5.6.70 只读确认：`sess.go` 的 `newUDPSession`（约 224–241 行）向 `chPostProcessing`（容量 `devBacklog=2048`）非阻塞发送，满时 `default` 分支直接丢包归还 buffer。

## 5. 本次掉速排查结果（只列数据支持）

- **可以确定**：
  - 退化可复现：单流从 25.53 → 22.26 → 6.12 MB/s；重传从 0.062% 升到 11.505%；SRTT 从 ≤73ms 升到几百至 1114ms。
  - 退化时公网 ICMP ping 仍为 66–67ms、0% 丢包，说明普通 ICMP 往返路径未同步恶化。
  - 重启本机客户端无效（仍 7.07 MB/s，10.88% 重传；且服务端短暂出现 8 个会话）。
  - 重启 AWS xu-one 后短暂升至 10.21 MB/s，但仍远低于基线，重传 6.74%。
  - 退化相邻时段：直连 SSH 26.87 MB/s > filefox 18.38 MB/s > Xu-One 10.21–13.50 MB/s；支持“问题集中在隧道侧而非公网直连路径”，但直连用的是 SSH 端口而非裸 HTTP。
- **未知**：
  - 退化的直接原因未知；未定位到具体是 KCP、FakeTCP、会话状态、限速器、客户端还是线路队列。
  - 不能判断 filefox 18.38 MB/s 与 Xu-One 差距的稳定比例（仅一次样本）。
  - 不能判断换端口是否恢复（未执行）。
  - 不能判断 FlClash 是否对退化有影响（只观察保持运行，未关闭）。

## 6. 未解决问题

1. 隧道单流偶发从 ~25 MB/s 掉到 6–13 MB/s（伴随 KCP 重传/SRTT 暴增，但 ICMP 正常），根因未查明。
2. 多并发（4/8）尚未达到调优版 filefox 95% 的验收目标。
3. post limiter catch-up 已验证在单流下不是瓶颈，且默认关闭；pacer 重做（按目标时间调度、补偿超睡、限制补发、只保留一层限速）尚未实现，需等根因明确后再决定是否投入。
4. 换端口对比尚未执行（需要改防火墙/安全组，用户要求改动前先告知）。

## 7. 下次第一步：换端口对比

1. 先告知用户并确认允许修改 AWS 防火墙/安全组。
2. 选择新的 Xu-One 隧道端口（例如 4100），同步修改：
   - AWS `/etc/xu-one/config.json` 的 `port`；
   - AWS 安全组入站 TCP 新端口；
   - AWS iptables OUTPUT 中 `--sport 4000` 的 RST DROP 规则改为新端口（或临时移除并确认行为）；
   - 本地 `C:\Program Files\XuOne-2\config.json` 的 server 端口。
3. 重启 `xu-one` 与本地客户端，等待 4 个会话并预热，然后做单流 30 秒测试；记录速度、重传率、SRTT、本机网卡 RX、隧道载荷、空闲 ping。
4. 若正常：对比新旧端口，再决定后续；若仍退化：保持用户指定的无代码改动约束，转向会话状态/抓包定位。