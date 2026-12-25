# HANDOFF —— Xu-Top 改动流水

> 约定：每轮改动在本文件追加一条记录（日期、改动、验证、遗留），并同步 `THIRD_PARTY_NOTICES.md`，然后 commit+push main。任务全文见 `docs/HANDOFF-UDP.md`。

## 2026-12-25 项目初始化

- 在 GitHub 新建公开仓库 `ZhMim99/Xu-Top`，本地根目录 `E:\ai\Xu-Top`。
- 迁移任务基线：`docs/HANDOFF-UDP.md`（全文，内容同 Xu-One `docs/HANDOFF-UDP.md` @ `a97e41d`）。
- 建立本流水文件与 `THIRD_PARTY_NOTICES.md`；复制 Xu-One 的 AGPL-3.0 `LICENSE`。
- `.gitignore` 排除了本机遗留文件与嵌套仓库（`Xu-One/`、`xu-upstream/`、`.tools/`、安装包、zip/docx/exe 等），这些不入库。
- 代码改动在 `E:\ai\Xu-Top\Xu-One`（分支 `port-kcp-over-tcp`）进行（原记录为 `E:\ai\Xu-one\Xu-One`，该旧副本现为只读基线，勿改）；本项目只做任务文档与记录。
- 当前状态快照（继承自基线）：
  - 已做：autoCC cwnd 上限 1MiB、udpfec watchdog、FEC socket 4MiB、quic-go Stream.Close 泄漏修复、parity 2%、自研 `cc: rate`（固定+自适应）、RTT 判据 2×minRTT、`XU_AUTO_DEBUG` 诊断。
  - 未解决：① 高码率（≥~26–30MB/s pacing）~10s 假死（疑似线路限速/丢包 + CC 卡死）；② 每新连接 ~2s 爬坡（源站 TCP 慢启动，非隧道问题）；③ TCP 稳态 25–30MB/s，UDP 被 30MB/s 上限卡住。
  - 下一步建议：tcpdump 定位假死丢包位置；CC 加 ">500ms 无新 ack 硬重置 cwnd/PTO" 解卡；试 cwnd 2MiB / 28MB/s 触发边界；弄清 bps vs pps 限速；无丢包时探 33–37MB/s；调 FEC K/m 与 ack 频率；必要时对比 `transport: quic`。
- 本轮无代码改动、无线上操作。

## 2026-12-25 第 1 轮诊断：假死根因定位 = AWS ENA 突发带宽额度耗尽（非线路、非客户端）

- 操作（AWS，均按基线流程）：备份 `/etc/xu/server.yaml` → `server.yaml.bak-20261225`；开 `XU_AUTO_DEBUG=1` 重启 xu；tcpdump 抓 UDP 4433（160B 快照，用后即删）；本机 10808 连跑多轮 proof.ovh 100MB + 客户端网卡 200ms 采样。结束后已关调试、重启复原、清理抓包。未动端口/防火墙/TCP 主链路/SGLite/Release。
- 复现：连续 4 轮快跑时 3 次 ~7–8s 假死（UTC 01:45:08–15 / :23–26 / :34–42），特征与基线一致：cwnd 顶死 4MiB、ACK 停、srtt 线性涨、~8s 瞬时恢复。
- 证据链（四方对齐）：
  1. 服务端 tcpdump：假死期间出口仅 ~500pps（正常 24800pps）——服务器真的没发，非 socket/网卡堆积；
  2. 服务端内核：`netstat -su` 0 错误 0 丢弃；
  3. 客户端网卡采样：正常段满速 31.5MB/s 进方向，假死段线路静默；空闲 4 分钟后的一轮把 123MB（含 FEC）3.9s 干净收完，尾部 down=true 为传输结束误报；
  4. **决定性**：EN-A 网卡计数器 `bw_out_allowance_exceeded=5,381,131`、`pps_allowance_exceeded=2,372,438`——典型突发型实例（t 系）网络额度耗尽被 AWS 限速的特征。
- 验证：连续两轮 ~19.5MB/s（≈156Mbps）跑量，计数器零增量、零假死；而 30MB/s（≈240Mbps）必触发。墙在 156–240Mbps 之间，属实例侧，与运营商/客户端/CC 算法无关。
- 结论与影响：
  - 基线"未解决 1（~10s 假死）"根因即此；把上限压到 26MB/s 只是延缓额度耗尽，方向正确但非终点；
  - 在这台实例上持续冲 ≥30MB/s 没有意义，额度耗尽后反被限速 8s；
  - TCP 主链路 brutal 300Mbps 长时跑量理论上撞同一堵墙，只是 TCP 平滑退化不易察觉（本轮未动、未测 TCP）。
- 待用户决策（不擅动）：
  1. 是否维持 26MB/s 上限（现状，推荐先维持）；
  2. 是否给 CC 加"解卡"（>500ms 无新 ACK 硬重置 cwnd/PTO，限速惩罚期内低码率探测而非冻结 8s）——可做，属 xu 代码改动；
  3. 是否换固定带宽实例型号（有费用，需用户在 AWS 控制台操作/确认；本机 IMDS 被禁无法查型号）。
- 本轮无代码改动；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 2 轮：解卡看门狗落地（用户选方案 2）+ 16 轮压测验证

- 决策：用户对第 1 轮待决策项回复"2" → 给 CC 加解卡机制。
- 代码（工作副本 `E:\ai\Xu-Top\Xu-One`，分支 `port-kcp-over-tcp`）：`xu/internal/transport/rate_cc.go` +61 行，commit `7ca1c4d`：
  - 触发：持续发送且 inflight ≥ maxDatagramSize 且 >500ms 无新 ACK（每 500ms 至多重置一次）；
  - 动作：清 pacing 桶 + 放行 8 个 cwnd 外探测包；ACK 一恢复（OnPacketAcked）即回正常 cwnd/pacing，不改 bps，速率回收交给既有 AIMD，误触发代价仅探测包；
  - `XU_AUTO_DEBUG` 下打印 `xu rate[unstuck]`。
- 部署：本地构建 linux/amd64 → AWS `/usr/local/bin/xu`（md5 与本地一致）→ 重启 `xu.service`。未动端口/防火墙/TCP 主链路/SGLite/Release。
- 验证（proof.ovh 100MB 单流连续两批共 16 轮，https 需 `-L`，http 已 301）：
  - 正常轮稳态 ~20MB/s（5.2–5.5s/100MB），服务端 dbg 稳态 delivered=30MB/s 档、loss 0；
  - 2 次轻微卡顿（03:24:48、03:26:02 UTC）：srtt 仅涨到 ~1s、loss 10–32%，AIMD 自动 30→15.66MB/s 降速，~5–8s 自愈；看门狗**未误触发**（轻微卡顿期间 ACK 未完全断流，未到 500ms 阈值，符合保守设计）；
  - 完整假死（8–10s、srtt→8.9s）本轮 16 次未复现（历史概率 3/16，样本不足），未捕获到 unstuck 实际触发；看门狗定位为"完全 ACK 断流"场景的兜底；
  - 第 9–10 轮源站返回 429（proof.ovh 限流，经隧道正常回传，链路本身无恙），后续测速需等冷却或换源（换源需问用户）。
- 补丁二（冻结钳制）**决定不做**：看门狗已覆盖完整冻结，轻微卡顿由 AIMD  graceful 处理，避免双机制叠加。
- 复原：`XU_AUTO_DEBUG` 已 unset 并重启 xu（服务 active、进程环境确认无该变量）。
- `THIRD_PARTY_NOTICES.md`：无新依赖，无变化。
- 提交：Xu-One `7ca1c4d` 已推送 github（`port-kcp-over-tcp` 新分支 + `main` 快进 a97e41d..7ca1c4d）；本仓库随本条 commit 推送 main。
- 遗留/下一步：
  1. 等源站 429 冷却后复测，或经用户同意换大文件测速源；
  2. 线上观察 `xu rate[unstuck]` 实际触发记录（可临时开 XU_AUTO_DEBUG 收集）；
  3. YouTube 4K 真实体感若仍不及 TCP：对比 bps 上限 26/28/30 或 `transport: quic` 对照组；
  4. AWS 实例 ENA 突发额度仍是硬墙（第 1 轮结论），不建议长期持续 ≥30MB/s。

## 2026-12-25 会话交接摘要（第 2 轮结束时）

### 任务目标与总体进度
- 目标：改进 Xu-One 的 UDP 链路（xu），追上/超过 TCP 主链路；最终验收只看 YouTube 4K 真实体感，测速只是参考（任务全文见 `docs/HANDOFF-UDP.md`）。
- 总体进度：假死根因已定位（第 1 轮：AWS ENA 突发带宽额度耗尽，非线路/客户端/CC）；CC 解卡看门狗已实现并部署（第 2 轮，用户选方案 2）；16 轮压测无假死、看门狗无误触发。**YouTube 4K 真实体感对比尚未做，最终验收未闭环。**

### 环境与路径
- 任务/文档仓库：`E:\ai\Xu-Top`，分支 `main`，remote `github` = github.com/ZhMim99/Xu-Top（本摘要 commit 后以 `git log -1` 为准）。
- 代码工作副本：`E:\ai\Xu-Top\Xu-One`，分支 `port-kcp-over-tcp`，HEAD `7ca1c4d`，remote `github` = github.com/ZhMim99/Xu-One（已推送 `main` 快进至 `7ca1c4d` + 同名分支）。旧副本 `E:\ai\Xu-one\Xu-One` 是只读基线，**不要改**。
- 核心文件：`E:\ai\Xu-Top\Xu-One\xu\internal\transport\rate_cc.go`（自适应 CC + 解卡看门狗）。
- 构建：Go 不在 PATH，用 `C:\Program Files\Go\bin\go.exe`；linux 构建需 `GOTOOLCHAIN=auto`、`GOPROXY=https://goproxy.cn,direct`、`CGO_ENABLED=0`、`GOOS=linux GOARCH=amd64`。
- AWS 操作必须走 `& $env:TEMP\xu-ssh\ssh-go.ps1 -Cmd '<cmd>' -HostAlias aws`（直接 ssh 会超时）；服务端 `/usr/local/bin/xu` + `xu.service`（配置 `/etc/xu/server.yaml`，UDP 4433）；journal 时间戳是 UTC（本机 +8h）。
- git push 用 `$env:GIT_ASKPASS="$env:TEMP\xu-ssh\askpass-gh.cmd"`（GCM 默认会弹窗卡死）；不打印 token。
- 本地客户端任务 `XuOneUdpClient`（SOCKS 10808）运行中；FlClash（7890）必须保持运行。

### 已完成
1. 第 1 轮诊断（无代码改动）：假死根因 = AWS ENA 突发带宽额度耗尽。证据：服务器 tcpdump + 客户端网卡采样 + ENA 计数器（`bw_out_allowance_exceeded`/`pps_allowance_exceeded`）+ 156Mbps 跑量零增量对照。墙在 156–240Mbps 之间，属实例侧。详见本文件第 1 轮记录。
2. 第 2 轮解卡看门狗：`xu/internal/transport/rate_cc.go` +61 行，Xu-One commit `7ca1c4d`（已推送 github main + 分支）。机制：持续发送且 inflight 顶满、>500ms 无新 ACK → 清 pacing 桶 + 放行 8 个 cwnd 外探测包；ACK 恢复即回正常，不改 bps。验证：已部署 AWS（md5 与本地构建一致）+ 16 轮 proof.ovh 100MB 单流压测——正常轮稳态 ~20MB/s（服务端 dbg 30MB/s 档、loss 0）；2 次轻微卡顿（srtt 仅 ~1s）由既有 AIMD 5–8s 自愈，看门狗无误触发；完整假死（历史 3/16 概率）本轮未复现，未捕获 unstuck 日志。
3. 现场复原：`XU_AUTO_DEBUG` 已 unset 并重启 xu（服务 active、进程环境确认无该变量）；`THIRD_PARTY_NOTICES.md` 无新依赖、无变化；未动端口/防火墙/TCP 主链路/SGLite/Release。

### 关键决策与约束
- 已否决：补丁二「冻结钳制」——看门狗已覆盖完整冻结（ACK 完全断流）场景，轻微卡顿由 AIMD graceful 处理，不叠加双机制（理由见第 2 轮记录）。
- 不能动：TCP 主链路（`internal/kco`、`xuone-*`）；破音生产机上其它服务；FlClash 保持运行；不打印任何 PSK/密码/token；改前先备份。
- 动前必须问用户：改端口、防火墙、其它协议、SGLite、发 Release、换测速源、换 AWS 实例（有费用）。
- bps 上限维持现状 26MB/s 规避策略（第 1 轮结论：持续 ≥30MB/s 必触发 ENA 额度耗尽）。

### 未完成 TODO
1. 复测/换源：等 proof.ovh 429 限流冷却后连跑 4–6 轮单流，或先问用户换大文件测速源。验收：稳态 ≥19MB/s 且无异常慢轮。
2. 收集线上 `xu rate[unstuck]` 实际触发记录：临时 `systemctl set-environment XU_AUTO_DEBUG=1` + 重启 xu → 高码率时段观察 → `systemctl unset-environment` 复原。验收：抓到 ≥1 条 unstuck 日志（含触发前后 srtt/inflight 上下文），或确认约定时段内未触发。
3. YouTube 4K 真实体感对比（最终验收）：分别经 UDP 10808 与 TCP 1081 播放 4K 视频，记录卡顿次数/码率稳定性/起播时间。验收：给出"UDP 追上/超过 TCP"的明确结论。
4. 若体感不及 TCP：单变量对比 bps 上限 26/28/30MB/s，或 `transport: quic` 对照组（注意 30MB/s 会触发 ENA 墙，仅短时）。验收：产出是否上调上限的数据结论。
5. 挂起项（被 ENA 额度硬墙阻塞，需用户决策换实例后才做）：无丢包时把上限探到 33–37MB/s、FEC K/m 与 ack 频率调优、tcpdump 复抓完整假死现场。

### 已知坑
- proof.ovh.net：http 已 301，必须 `https://` + `curl -L`；连续 ~8–10 轮后源站 429 限流（经隧道正常回传，非链路问题），继续压测前先冷却或换源（换源须问用户）。
- 存在两个 Xu-One 工作副本：统一用 `E:\ai\Xu-Top\Xu-One`（提交推送都在这）；`E:\ai\Xu-one\Xu-One` 是旧基线，不动。
- AWS ENA 突发额度硬墙：持续 ~≥30MB/s（~240Mbps）会触发 8–10s 额度耗尽型限速；实例型号未确认（本机 IMDS 被禁，无法查）。
- 直接 `ssh root@43.99.98.162` 超时，必须走 ssh-go.ps1 封装；`-Cmd` 里 `md5sum` 必须带文件参数（无参数会读 stdin 挂死会话）；嵌套引号小心。
- go 不在 PATH（用完整路径 + GOTOOLCHAIN=auto）；git push 别用默认 GCM；journalctl 是 UTC。
- 外层仓库有未跟踪的 `backups/`，属本机备份，刻意不入库。

### 给下一个会话的第一句话（可直接复制）
本会话接续 `E:\ai\Xu-Top\HANDOFF.md` 末尾的「会话交接摘要（第 2 轮结束时）」：先完整读该文件与 `docs\HANDOFF-UDP.md`，并用 git log 核对两个仓库状态（代码仓 `E:\ai\Xu-Top\Xu-One` HEAD 应为 `7ca1c4d`）。当前按 TODO 顺序推进：先复测（proof.ovh 冷却后，或问我是否换测速源），再做 YouTube 4K 真实体感对比（UDP 10808 vs TCP 1081）。所有原约束继续有效。
## 2026-12-25 第 3 轮：复测通过 + 双端更新至 7ca1c4d + 发现 debug 日志开销（YouTube 体验测试移交用户）

- 复测（TODO 1，验收通过）：proof.ovh 429 已冷却，6 轮单流全部 200，速率 18.6 / 19.7 / 20.1 / 19.8 / 20.0 / 20.1 MB/s，稳态 ~20MB/s 恢复、无异常慢轮。
- 环境修复：本机今晨 8:07 重启后 Hyper-V/WSL 预留 TCP 排除范围 1050-1149，导致 TCP 客户端 1081（及 1082）绑定失败（错误 10013，开机即现）。处理：`Restart-Service winnat` 释放预留（WSL 发行版均已停止，无影响），1081 恢复绑定并启动 XuOneClient2。**若重启后复发，同样方法处理；根治可考虑调整 TCP 动态端口范围或 WSL 保留（需用户决策）。**
- 本地客户端更新：`C:\Program Files\XuOne-2\xu.exe` 由 12/24 旧构建换成 7ca1c4d 新构建（含解卡看门狗，md5 F8FA9EDE0FFB812D10BA2D0084D6C587）。旧件备份 `E:\ai\Xu-Top\backups\xu.exe.bak-20261225-round3`。该 exe 被 3 个 UDP 任务共享（XuOneUdpClient / -bre / -sglite），替换需先 End 全部三个任务再 Run。三个端口 10808/10809/10810 已验证监听。
- 服务端核对：AWS `/usr/local/bin/xu` md5 与本地 7ca1c4d 构建一致（edfca732cf2a18e10ab66c9484b3f964），xu.service active。
- 重要发现：`XU_AUTO_DEBUG=1` 有明显吞吐开销——开调试期间 UDP 稳态从 ~19.5-20 掉到 ~13.5MB/s（约 -30%），关调试并重启后立即恢复（19.6 / 19.4）。A/B 同时段 TCP 1081 对照 ~18MB/s 排除源站波动。**结论：收集 unstuck 日志（TODO 2）与公平的性能/体感测试不能兼得；日常与体验测试应保持 debug 关闭。** 当前已 unset 并复原。
- YouTube 4K 体感对比（TODO 3）：用户决定亲自实测，本会话不做浏览器自动化。双端已就绪：UDP 10808（新客户端）与 TCP 1081（已修复启动）均可用，FlClash 7890 在跑。
- 备选 4K 测试视频（经隧道搜得，标题含 4K，运行时未逐一验证 2160p）：aqK/Big Buck Bunny 类搜索结果 videoId 如 `aqK...`（见会话记录），用户可自选常用 4K 源。
- 本轮无代码改动；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 4 轮：A+B 实测失败并回滚——上限不是可以直接抬的

- 改动（Xu-One `5d27881`，已部署）：rate_cc 自适应档 A=cap 30→36MB/s、B=起步 8→16MB/s + up 1.15→1.25。动机：YouTube 4K 截图 UDP 235 vs TCP 301Mbps。
- 实测（proof.ovh 100MB，debug 关）：4 轮全崩——3.5（29.9s）/ 7.0 / 7.2 / 7.0 MB/s，对比基线 ~19.5。
- 回滚（Xu-One `62f5bc3`，分支+main 已推，AWS 已部署 md5 663d2930…，旧二进制备份 /usr/local/bin/xu.bak-7ca1c4d 仍为 A+B 版可对照）：复测 16.5 / 19.8 / 7.0 MB/s——基线恢复，但第 3 轮仍出 7.0，说明基线下也偶发坏轮（源站/ENA/线路波动），A+B 是"全崩"的主因但非唯一变量。
- 结论：① 抬 cap 到 36 会更深撞 AWS ENA 额度墙/线路 UDP 限制，pacing 越 aggressive  stall 循环越重，看门狗兜不住持续态；② "UDP 比 TCP 慢 22%"不能靠直接对齐 cap 解决；③ 当前已知良好配置 = 7ca1c4d 参数（cap 30、起步 8、up 1.15）。
- 下一步候选（待用户选）：A) 临时开 XU_AUTO_DEBUG 重跑一次 A+B 抓崩溃机理日志（bps 曲线/unstuck 事件）再对症设计；B) 设计"突发容忍 pacer"（token bucket 允许短时超 cap，匹配 YouTube 阵发段下载而不持续超限）；C) 接受现状——UDP 4K 掉帧 0/2011 优于 TCP 1/1693，缓冲相当，体感已追平。
- 注意：debug 日志开销 -30% 吞吐（第 3 轮结论），诊断轮数据不能当性能基线。

## 2026-12-25 第 5 轮：burst 头room 实验失败——"抬高峰值速度"路线判死

- 用户诉求：YouTube 拖动时要 TCP 那样的峰值速度（UDP 235 vs TCP 301Mbps）。
- 实验 C（stash 未合并，`git stash` "burst-token-bucket-experiment"）：token bucket 容量 4ms→0.5s 突发头room（峰值可超 cap，稳态不变）。部署 md5 8c3210f3…。
- 结果：3 轮 4.8 / 3.8 / 9.1 MB/s 全烂；同时刻服务器直连 proof.ovh 29.45MB/s 健康 → 问题在 UDP 隧道路径本身。回滚基线（md5 663d2930…）复测 4.9 / 19.6 / 20.1（2/3 好）。
- 结论：本路径（家↔AWS UDP）惩罚激进 pacing，三次验证一致（A+B 全崩、burst 桶全崩、基线多数好）。**"把 UDP 峰值抬到 TCP 水平"在现有环境下走不通**；TCP 的 301Mbps 是线路对 TCP 的容忍度，UDP 一激进就被限。
- 当前状态：服务器=基线 62f5bc3（md5 663d2930…），工作区干净；备份链 /usr/local/bin/xu.bak-5d27881-ab（A+B）、xu.bak-62f5bc3-base（基线）。
- 遗留真问题：基线也 ~1/3 坏轮（4.9MB/s），且坏轮频率随时间上升（今天 6/6 好 → 1/3 → 更频繁），疑似累计性限流（ISP UDP QoS 或 ENA 额度）。坏轮对拖动体验的伤害大于 235 vs 301 的峰值差。
- 下一步候选：① 开 XU_AUTO_DEBUG 抓一个坏轮的机理日志（是 stall/看门狗/被限速），对症修稳定性；② 接受现状（UDP 4K 体感已接近 TCP、掉帧更少）。

## 2026-12-25 第 6 轮：rate@230 定速档落地双端（FEC 2% 已在 HEAD），实测 18-19MB/s ≈ TCP

- 背景：另一会话报告"FEC parity 目标 0.5%→2% + down_mbps 230 定速，UDP 稳定 18-19MB/s 与 TCP 持平"。核实：commit `c569677` 实际**存在**于 Xu-One 仓库且是 HEAD `62f5bc3` 的祖先（此前一次核查误报不存在，可能是当时 fetch 滞后）；FEC 2% 改动已在基线二进制里（AWS md5 663d2930… 即 62f5bc3 构建）。缺的是**配置**：AWS `down_mbps` 与本机 `up_mbps` 都还是 0。
- 操作：
  - AWS：备份 `/etc/xu/server.yaml.bak-rate230` → `down_mbps: 0→230` → 重启 xu，active；确认无 XU_AUTO_DEBUG 残留。
  - 本机：备份 `xu-client.yaml.bak-pre20` → `up_mbps: 0→20` → 重启 XuOneUdpClient，10808 正常监听。
- 实测（proof.ovh 100MB，-L，debug 关）：
  - UDP 10808：19.0 / 17.4 / 19.0 MB/s（三连，符合 18-19 档）；
  - 同刻 TCP 1081：1 次 60s 超时（线路抽风，历史常见）/ 17.5 MB/s。
- 结论：rate@230 + FEC 2% 与另一会话报告一致，双端已对齐，等用户亲自做 YouTube 4K 体感对比。
- 遗留：① 服务端重启/重连后头 1-2 次下载偏慢（6-9MB/s 爬坡）——warm-up 探针方案备用，用户实测反馈后再决定；② 基线偶发坏轮（~1/3，疑似累计性限流）仍未解，稳定性诊断待 bad-round 复现时开 XU_AUTO_DEBUG 抓机理。
- GitHub 凭证弹窗修复：两仓（Xu-One、Xu-Top）现均配置 `credential.helper = store --file=C:/Users/Administrator/.config/xuone-git-credentials`（优先于系统级 GCM manager），`push --dry-run` 双仓静默通过，不再弹选择框；Xu-One 分支补了 upstream 跟踪。
- 本轮无代码改动；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 7 轮：down_mbps 230→300 试验失败即回滚——YouTube seek 峰值差距 = 定速档天花板 vs ENA 墙，二者不可兼得

- 背景：用户 YouTube stats for nerds 实测——拖动 seek 时 UDP 峰值 ~218K Kbps、TCP ~313K。诊断：UDP 的 ~22 万上限正是 `down_mbps: 230` 定速档的天花板（TCP 侧是 brutal 300 + auto_tune，无此钉死）。
- 试验：AWS `down_mbps: 230→300`（备份 server.yaml.bak-rate230-r6）→ proof.ovh 三连 **3.5 / 3.7 / 4.3 MB/s 全崩**——与第 4 轮 A+B、第 5 轮 burst 桶同签名。线上码率 ≥~240Mbps 持续即撞 AWS ENA 突发额度墙（第 1 轮已定位），300 档必崩。
- 回滚：恢复 230 → 重启后第一发 5.0（突发额度被打光的余波），冷却 45s 后三连 **17.6 / 18.4 / 18.8** 恢复正常。
- 结论：在本实例（突发型 t 系）上"UDP 达到 TCP 的 seek 峰值（≥300Mbps）"**物理不可达**——不是配置或算法问题，是实例网络额度墙 + 线路对持续 UDP 的 QoS。三次独立实验（A+B、burst 桶、rate300）一致。真正解法只有换非突发型/固定带宽实例（需用户决策，有成本）。
- 体感备注：用户两张 nerds 截图里 UDP 的 buffer health 25.6s（vs TCP 17.7s）、掉帧 0/2132——缓冲和流畅度并不差，差距集中在 seek 瞬间峰值。
- 现状：AWS = rate@230（active，健康），本机 = up_mbps 20 + udpfec，10808/1081 正常。
- 本轮无代码改动；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 8 轮：用户拍板"接受现状"——UDP 性能工作收尾归档

- 决策：用户确认接受 UDP 现状（seek 峰值差距 = 实例 ENA 额度墙，换实例未采用；流畅度/缓冲 UDP 不劣于 TCP）。
- 文档更新：`docs/HANDOFF-UDP.md` 同步到实际状态——服务端 `down_mbps: 230`、客户端 `up_mbps: 20`，新增"最终决策"段（含遗留清单：坏轮冷却恢复、重启爬坡、≥260 必崩的档位红线），原"建议下一步"改为历史存档。
- 双端运行状态：AWS rate@230 active（备份链完整），本机 XuOneUdpClient 10808 正常，TCP 1081 正常，FlClash 7890 在跑。
- 本轮无代码改动、无线上变更；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 9 轮：定速档逐档试探——250 为最高可用值（用户要求"能再快点就再快点"）

- 方法：AWS `down_mbps` 逐档上调，每档 5 连 proof.ovh 100MB（间隔 15s），崩则回退。
- 结果：
  - **250：19.2 / 19.8 / 18.3 / 19.5 / 19.7 —— 五连全好，均值 ~19.3，略优于 230 的 ~18.7**；
  - 260：4.0 / 9.1 / 9.1 / 9.3 / 7.8 —— 全崩，墙在 250–260 之间；
  - （第 7 轮 300：3.5–4.3 全崩。）
- 落定：`down_mbps: 250`，重启后三连验证 19.3 / 20.0 / 20.0。红线：≥260 必崩（ENA 额度墙，突发型实例硬限制）。
- YouTube seek 峰值预期：250 档对应 ~25 万 Kb/s，比 230 档（~22 万）略升，但距 TCP 31 万仍有物理差距（见第 7 轮结论）。
- 本轮无代码改动；`docs/HANDOFF-UDP.md` 配置与红线已同步；`THIRD_PARTY_NOTICES.md` 无变化。

## 2026-12-25 第 10 轮：全量发布——项目代码快照入库 + GitHub Release v1.0.0（用户要求"全更新，包括 Releases"）

- `xu-one-code/`：Xu-One @ `62f5bc3` 完整代码快照入库 Xu-Top（337 文件，97346 行；dist/二进制按 .gitignore 排除），README 增加目录说明；权威开发仓库仍是 github.com/ZhMim99/Xu-One。
- Release：Xu-Top 仓库打 tag `v1.0.0` 并发布，附 4 个从 62f5bc3 全新构建的二进制（xu / xuone-client × windows / linux，MD5 见 release notes）。
- 构建校验：xu-linux-amd64 MD5 318E691A…（与 AWS 在跑的 663d2930… 不同源——AWS 为更早一次构建，功能同源 62f5bc3；下次部署可用新构建对齐）。
- 提交：Xu-Top `72b34e8`（快照）+ tag v1.0.0 已推送；本轮无代码改动。

## 2026-12-25 会话交接摘要（第 10 轮结束 · 项目收尾）

### 任务目标与最终结论
- 目标：改进 Xu-One UDP 链路（xu，本地 10808）的吞吐/稳定性，使 YouTube 4K 真实体感对标 TCP 主链路（1081）。
- **最终结论（已收尾）**：用户拍板**接受现状**。UDP 定速 ``down_mbps: 250`` 为本机最高可用档（红线 ≥260 必崩）；seek 峰值差距（UDP ~218Mbps vs TCP ~313Mbps）根因 = AWS ENA 突发带宽额度墙，三次独立实验（第 4/7/9 轮）证实抬档不可行，**换固定带宽实例是唯一提速途径（涉及费用，用户未采用）**。项目已全量发布：Xu-Top 仓库含完整代码快照 + GitHub Release v1.0.0。

### 环境与路径（以 git 为准）
- 文档/收尾仓：``E:\ai\Xu-Top``（remote github = github.com/ZhMim99/Xu-Top），分支 main；tag ``v1.0.0``；含 ``xu-one-code/`` 全量代码快照（对应 Xu-One @ ``62f5bc3``）。
- 权威代码仓：``E:\ai\Xu-Top\Xu-One``，分支 ``port-kcp-over-tcp``，HEAD ``62f5bc3``；远端 main 与 port-kcp-over-tcp 均为 ``62f5bc3``（已核实一致）；tags 至 v0.7.3。
- 文档仓第二工作副本：``E:\ai\Xu-Top\Xu-One-v030``（已 gitignore，仅本地）。
- AWS 最终配置：服务端 ``down_mbps: 250``（server.yaml），备份 ``/etc/xu/server.yaml.bak-*``（AWS 上）；在跑二进制 md5 ``663d2930…``（62f5bc3 同源早期构建；Release 新构建 md5 ``318E691A…``，下次部署可对齐）。
- 客户端最终配置：``up_mbps: 20`` + ``down_mbps: 250``（本机 xu 配置），旧配置备份在客户端配置目录 ``*.bak``。
- SSH 走 ``%TEMP%\xu-ssh\`` 下 askpass/known_hosts 封装（``scripts`` 目录有部署脚本）；**任何会话不得打印/粘贴 PSK、密码、token**。

### 已完成（第 3–10 轮要点，均可 git log 核实）
- 第 3 轮（``6390439``）：复测通过，双端更新至 ``7ca1c4d``；发现 debug 日志开销 −30%；1081 端口修复。验证：测速 + YouTube 体感（移交用户）。
- 第 4 轮（``ecec1a8``）：A+B pacing 实测失败回滚——上限不是可以直接抬的。验证：回滚后测速回到基线。
- 第 5 轮（``0c6b73d``）：burst 头 room 实验失败，抬峰值路线判死，基线恢复（服务端二进制 md5 ``663d2930…``）。
- 第 6 轮（``60c4e33``）：rate@230 双端落地（AWS down 230 / 本机 up 20），实测 UDP 17.4–19.0 ≈ TCP；外部转述的 ``c569677`` 核实存在于 Xu-One；GitHub 凭证弹窗修复（两仓 credential.helper=store，push 静默验证）。
- 第 7 轮（``d735395``）：down_mbps 300 试验即崩即回滚；用户 nerds 截图定位 seek 差距 = ENA 额度墙；用户拍板接受现状。验证：230 回滚后三连测 17.6–18.8。
- 第 8 轮（``2e17093``）：HANDOFF-UDP.md 同步实际配置 + 最终决策段归档。
- 第 9 轮（``dad772e``）：逐档试探落定 **250**（五连+三连全好，均值 ~19.6；260 五连全崩 4–9MB/s），红线 ≥260 写入文档。验证：回滚 250 后三连 19.3–20.0。
- 第 10 轮（``72b34e8`` + ``7c04eeb``，tag ``v1.0.0``）：``xu-one-code/`` 全量快照入库（337 文件）+ GitHub Release v1.0.0（xu/xuone-client × win/linux 四资产，MD5 表在 release notes）。验证：``git ls-remote`` + releases 页面。

### 关键决策与约束（继续有效）
- 已否决方案：A+B pacing、burst 头 room 抬峰、down_mbps ≥260（含 300）、debug 日志常态化（−30% 吞吐）。
- 红线：定速档 **≥260 必崩**；250 是当前实例实用上限。
- 不能动：TCP 主链路（1081）、SGLite、端口/防火墙、PSK。
- 动前必须问用户：换实例（费用）、改端口/防火墙/其它协议、发新 Release、改测速源（proof.ovh 有限流，冷却或换源需问）。
- 提交纪律：代码只提交/推送 ``E:\ai\Xu-Top\Xu-One``；``xu-one-code/`` 是发布快照**不要当代码改**；每轮改动更新 HANDOFF.md（+涉代码时 THIRD_PARTY_NOTICES.md）并 commit+push。

### 遗留与挂起
- **坏轮 ~1/3**：疑似线路累计性限流，表现为一轮测速突然 4–9MB/s；冷却 30–60s 即恢复。未做根因抓包（需开着 XU_AUTO_DEBUG 抓，代价 −30% 吞吐，仅诊断窗口可用）。
- **重启后爬坡**：连接建立头几秒偏慢（warm-up 速率探针方案已记录未实现）；日常长连不受影响。
- **提速需换固定带宽实例**：唯一根治 seek 差距的途径，涉及费用，等用户决定。

### 已知坑
- ``E:\ai\Xu-Top`` 下 ``release-dist/``（发布二进制+notes，已作为 GitHub Release v1.0.0 资产发布）与 ``backups/``（本机二进制备份）为未跟踪目录，现已在 ``.gitignore`` 显式忽略——**勿误提交、勿删除**（灾难恢复用）。
- 本机 exec 工具必须显式传 ``shell: "powershell"``，否则报假的参数解析错误。
- 涉及凭据/ token 文件名的命令会被安全层拒绝；一律走 ``%TEMP%\xu-ssh\`` 封装脚本，不要 cat token 文件。
- proof.ovh 测速源有限流，连续压测会失真——冷却或先问用户换源。
- AWS 服务器 journal 时间是 UTC；对比本地时间记得 +8。
- ``c569677``（外部转述 commit）确实存在于 Xu-One 历史，勿再误报"不存在"。

### 可选后续
- 无（任务已收尾）。若未来重启 UDP 线：① 换固定带宽实例后重探 ≥260 档位；② 可实现 warm-up 速率探针消掉重启爬坡；③ 坏轮可在诊断窗口开 XU_AUTO_DEBUG 抓机理。

### 给下一个会话的第一句话
> 本任务是 Xu-One UDP 性能改进的收尾归档（见 HANDOFF.md 末尾"会话交接摘要（第 10 轮结束）"）：任务已完成，除非用户提出排障或换实例后重启提速，否则不要改动任何配置；动手前先双仓 ``git status``/``git log`` 核实现状，红线 down_mbps ≥260 必崩。

## 2026-12-25 第 11 轮：换实例路线预核实——一键脚本可用性确认 + SGLite 出口排除

- 背景：用户希望 YouTube 4K seek 峰值真实达到 TCP 水平（~31 万 Kb/s）。当前突发型实例物理不可达（第 7/9 轮已证），唯一路径 = 换固定带宽实例后重探 ≥260 档位 + warm-up 探针。本轮为换实例做预核实，**无任何线上变更**。
- SGLite 出口排除（用户确认）：该线路为高延迟高丢包线路，不适合作 4K 出口，不再考虑部署 xu 服务端。
- 一键安装脚本可用性核实（全部只读）：
  - `scripts/onekey-server.sh`（Xu-One main，raw CDN）HTTP 200 可达；为双协议一键装（TCP 4000 xuone-server + UDP 4433 xu server），自动生成 PSK/systemd/防火墙并打印 Windows 客户端 BUNDLE。
  - 最新 Release v0.7.3 资产齐全：`xuone-server-linux-amd64` 与 `xu-linux-amd64.zip`（修改版 xu fork 构建，含 rate CC）均存在（302→CDN 验证）；v0.7.3 tag（b2147f8）含 `rate_cc.go`、2×minRTT 修复、1400B udpfec 包，与 HANDOFF 记录一致。
  - 客户端 `onekey-windows.bat`/`onekey-windows.ps1` 仍在 main，可用。
- 换实例时的已知注意点：
  1. 脚本生成的 `/etc/xu/server.yaml` 默认 `cc: rate` + `down_mbps: 0`（自适应档，上限 30MB/s≈240Mbps），**无 rate 档 down_mbps 环境变量覆盖**——新实例装完需手改 server.yaml 再从 260/300/350 起重探档位；
  2. 升级模式保留现有 server.yaml（不动 PSK/端口），仅全新安装生成新配置；
  3. 本机 IMDS 读不到 AWS 机型（元数据不可达），机型信息以 AWS 控制台为准。
- 结论：换新实例后 `curl -fsSL .../onekey-server.sh | sudo bash` 一条命令即可重建双协议服务端，脚本链路健康。等用户决策实例（类型/预算）后执行部署 + 档位重探 + warm-up 探针。
- 本轮无代码改动、无线上变更；`THIRD_PARTY_NOTICES.md` 无变化。
