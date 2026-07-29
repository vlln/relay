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
| BL-0001 | 存储模型 v2：多分支目录（records/ 纯数据 + manifest 管 HEAD/分支/状态），数据与指针分离，record schema 类型化 | 架构债（对标 harness-adapter ADR-0006，见 [relay-v2-research.md](relay-v2-research.md)） | planned | 首轮增量迭代（DESIGN：ADR-0002） |
| BL-0002 | tree ingress 不回 ready 帧：rpc 协议中所有控制类 ingress 均以 ready/error 收尾，唯 tree 只发 tree 帧，同步约定不对称（harness 需特殊处理） | SYSTEM_TEST 0003 黑盒 e2e 发现（v2 前即存在，非回归） | open | — |
| BL-0003 | fork lineage 的 parentSession 写入会话目录绝对路径而非 session id：manifest 泄漏本地路径、不利于 RELAY_HOME 迁移；字段语义与名字不符（v1 fork header 沿袭行为） | SYSTEM_TEST 0003 黑盒 e2e 发现（v1 沿袭，非回归） | open | — |
| BL-0004 | agents/base 引用 skill bio-reproducer 但不随仓库分发：无 ~/.relay/skills 的全新机器上 quickstart/first-run 报 "skill not found"；需决定随仓库分发 stub、改为可选引用，或在 quickstart/文档中显式安装 | SYSTEM_TEST 0003 沙箱验证发现（e2e 基建曾因此隐式依赖宿主机，已 stub 修复） | open | — |
