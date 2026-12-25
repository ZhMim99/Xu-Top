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
