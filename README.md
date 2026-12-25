# Xu-Top

Xu-One **UDP 链路（xu）性能改进**专项项目。

- 目标：UDP 链路追上/超过 TCP 主链路；最终以 **YouTube 4K 真实体感**为准，测速仅参考。
- 任务基线与完整交接说明：[`docs/HANDOFF-UDP.md`](docs/HANDOFF-UDP.md)
- 每轮改动流水：[`HANDOFF.md`](HANDOFF.md)
- 代码仓库（UDP 链路实际改动处）：github.com/ZhMim99/Xu-One，分支 `port-kcp-over-tcp`，嵌套模块 `xu/`。
- 本仓库只存放任务文档/记录，不含代码与任何凭据。

许可：与 Xu-One 一致，AGPL-3.0（见 `LICENSE`）。

## 目录说明

- `xu-one-code/`：Xu-One 项目完整代码快照（对应 github.com/ZhMim99/Xu-One @ 62f5bc3，分支 port-kcp-over-tcp；权威开发仓库仍是 Xu-One，本目录为发布快照）
- `HANDOFF.md`：任务交接与轮次记录
- `docs/HANDOFF-UDP.md`：UDP 链路性能任务基线与最终决策
