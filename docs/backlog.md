# Backlog

工程需求池：已进入工程域、待排期的需求。DESIGN 阶段迭代候选的唯一来源。

## 规则

- 只收**工程域需求**（已定性、可进入 DESIGN 的候选）。未定型、还需调研的想法不入此文件
- 编号 `BL-000x`，递增不复用
- 行序即优先级，高优先级在上
- 状态：`open`（待排期）→ `planned`（已进入迭代，「去向」填关联迭代/执行容器）→ `done`（已发布，「去向」填版本号）/ `dropped`（放弃，「去向」填原因）
- DESIGN 选定条目后改为 `planned`；RELEASE 发布完成后改为 `done`

## 条目

| 编号 | 需求 | 来源 | 状态 | 去向 |
|------|------|------|------|------|
| BL-0007 | 对外协议唯一化为 ACP v1：内核核心（records/投影/turn 循环/hook 调度）不动，ingress/egress wire 层替换为 ACP server 适配层（JSON-RPC 2.0 / NDJSON / stdio）。已定决策：①进程模型 1:1（一进程一会话，session/new 每进程受理一次）；②树能力走 `_relay/*` 扩展方法（rewind/navigate/edit/tree/fork）+ agentCapabilities._meta 能力公告，不识别扩展的 client 天然降级为线性 agent；③放弃 steer（turn 中注入），等价操作为 session/cancel + 重新 prompt，steer 路由与落轨迹逻辑删除；④直接替换旧 rpc 协议不并存，e2e harness 重写为 ACP client。附带收益：BL-0002（ready 收尾不对称）随旧协议消亡自然消解；session/request_permission 接 PreToolUse hook 的 ask 决策（补上预留未接线的 toolCallId/approved）；initialize 补齐握手/能力协商/协议版本/JSON-RPC 错误码。范围外：ACP v2 Draft（待稳定，只实现 v1）；fs/\*、terminal/\* client 方法（relay 工具直接读写本地工作区，不需要）。Grok 参考：x.ai/\* 扩展未用 `_` 前缀不合规，relay 走合规路线；fork 跟踪上游 session/fork RFD 以期未来收敛。体量预计不小于存储 v2，独立成迭代 | 架构决策讨论（对标 Grok ACP 原生实现，harness-adapter 调研 + ACP 官方仓库 ~/references/agent-client-protocol，2026-07-29） | planned | 迭代 v0.3.0（ACP 迁移） |
| BL-0003 | fork lineage 的 parentSession 写入会话目录绝对路径而非 session id：manifest 泄漏本地路径、不利于 RELAY_HOME 迁移；字段语义与名字不符（v1 fork header 沿袭行为） | SYSTEM_TEST 0003 黑盒 e2e 发现（v1 沿袭，非回归） | planned | 迭代 v0.3.0（随 `_relay/fork` 重新外化一并修正） |
| BL-0006 | 内核诊断日志收缩：① private/ 下 tool/MCP 的 kernel/stream.jsonl（原始 IPC 帧）与 history.jsonl（call/result/error）不再写入——history 与 records 的 tool_use/tool_result 块重复，协议违规与失败已由 BR-010 落入 records；② kernel/model-stream.jsonl、model.err.log 由 always-on 改为 opt-in debug 开关（默认关闭）——harness-adapter 九家调研：8/9 不持久化原始流（唯一例外 Grok 存逻辑 chunk 非 SSE 帧），调试走 opt-in 开关 + 独立诊断渠道（Claude Code --debug 模式），relay 是源系统无上游兜底故保留开关而非删除；③ private/ 路径收敛为 private/{tools,mcps}/\<name\>/（component 层有 _unknown 兜底证明不可靠填充）；shared/ 保留；保留 runtime/artifacts（工具进程自身 stderr/工作区，不在 records 中）。不涉及 records/manifest，无需布局版本升级 | 设计评审（会话目录结构讨论 + harness-adapter 九家 harness 调研，2026-07-29） | planned | 迭代 v0.3.0（搭 ACP 破坏性变更窗口一次落地） |
| BL-0005 | Windows 平台支持：release matrix 曾含 windows-amd64，但 internal/ipc 依赖 Unix 进程 API（Socketpair/Wait4/进程组），从未构建成功；v0.2.1 已从矩阵移除，真正的 Windows 适配（ipc 抽象层）需立项 | RELEASE 0004 发布管线失败复盘（hotfix v0.2.1 留档） | open | — |
| BL-0001 | 存储模型 v2：多分支目录（records/ 纯数据 + manifest 管 HEAD/分支/状态），数据与指针分离，record schema 类型化 | 架构债（对标 harness-adapter ADR-0006，见 [relay-v2-research.md](relay-v2-research.md)） | done | v0.2.0 |
| BL-0002 | tree ingress 不回 ready 帧：rpc 协议中所有控制类 ingress 均以 ready/error 收尾，唯 tree 只发 tree 帧，同步约定不对称（harness 需特殊处理） | SYSTEM_TEST 0003 黑盒 e2e 发现（v2 前即存在，非回归） | dropped | 由 BL-0007 替代——ACP 迁移后旧 rpc 协议整体消亡，ready 收尾约定不复存在，不单独修复 |
