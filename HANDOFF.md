# HANDOFF —— Xu-Top 改动流水

> 约定：每轮改动在本文件追加一条记录（日期、改动、验证、遗留），并同步 `THIRD_PARTY_NOTICES.md`，然后 commit+push main。任务全文见 `docs/HANDOFF-UDP.md`。

## 2026-12-25 项目初始化

- 在 GitHub 新建公开仓库 `ZhMim99/Xu-Top`，本地根目录 `E:\ai\Xu-Top`。
- 迁移任务基线：`docs/HANDOFF-UDP.md`（全文，内容同 Xu-One `docs/HANDOFF-UDP.md` @ `a97e41d`）。
- 建立本流水文件与 `THIRD_PARTY_NOTICES.md`；复制 Xu-One 的 AGPL-3.0 `LICENSE`。
- `.gitignore` 排除了本机遗留文件与嵌套仓库（`Xu-One/`、`xu-upstream/`、`.tools/`、安装包、zip/docx/exe 等），这些不入库。
- 代码改动仍在 `E:\ai\Xu-one\Xu-One`（分支 `port-kcp-over-tcp`）进行；本项目只做任务文档与记录。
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
