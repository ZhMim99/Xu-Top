# Third-party notices —— Xu-Top

本项目（Xu-Top）仅存放任务文档与交接记录，不直接包含第三方代码。

- 文档中引用的代码仓库：[ZhMim99/Xu-One](https://github.com/ZhMim99/Xu-One)（整体 AGPL-3.0，原 MIT 声明见其 `LICENSE-Xu-One-MIT`），其中包含：
  - kcp-over-tcp（v1.6.1 移植，AGPL-3.0，上游 https://github.com/filefox/kcp-over-tcp ）—— 位于 Xu-One `internal/kco/`，属 TCP 主链路，本项目不改动；
  - Xu（v0.7.2 基础 + 修改，版本串 `0.7.3-xuone.1`）—— 位于 Xu-One `xu/`，为本项目性能改进对象。
- 本文档集随仓库以 AGPL-3.0 发布（见 `LICENSE`），与 Xu-One 保持一致。
- 本仓库不存放任何 PSK、密码、token 或服务器凭据。
