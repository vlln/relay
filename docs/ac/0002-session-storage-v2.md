---
title: AC-0002 会话存储模型 v2 验收标准
description: 覆盖 ADR-0002 多分支目录存储模型的验收标准：record 纯净度、rewind/navigate/edit、隐式分叉与分支注册、fork、模型状态折叠、协议兼容、崩溃恢复。
type: ac
status: active
created: 2026-07-28T08:25:00Z
---

存储模型 v2（[ADR-0002](../adr/0002-storage-multibranch.md)，BL-0001）验收标准。与 [0001-session-kernel](0001-session-kernel.md)（现状契约）的关系：v2 实施后，本文件取代 0001 中存储相关场景成为权威。验证方式：自动化 = go test 断言（crash 类场景已在 spike/storage-v2-recovery 原型验证，DEVELOP 阶段以正式单测重述）；Agent 判定 = 语义判断。

---

# AC-0001: record 写入与纯净度（AR-001 / AR-002）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-N-1 | 新会话（records/main.jsonl 已建，HEAD.branch=main） | 1. 追加一条 user message | record 写入 records/main.jsonl 并 fsync；字段仅含 `{id, type, timestamp, message}`；manifest 不变（HEAD.recordId 不随消息持久化） | 自动化（v2 存储层单测） |
| AC-0001-N-2 | 会话含多条 record | 1. 遍历写出的全部 record | type 集合 ⊆ {message, compaction, branch_summary, model_change, model_options_change}；无任何 record 含 parentId / targetId / name 字段 | 自动化（AR-001 白名单断言） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-B-1 | HEAD 指向刚注册的空分支文件 | 1. 追加一条 message | record 追加到该分支文件第 1 行；行序即序，无前驱引用 | 自动化（v2 存储层单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-E-1 | 调用方尝试写入 5 种以外的 record type | 1. 调用存储层 Append | 编译期不可构造（类型化 struct 无此类型）或运行期返回明确错误 | 自动化（编译期 + 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-F-1 | append 多条 record 后进程终止 | 1. 重新打开会话 | 全部已 fsync 的 record 完好可读，行序不变；活跃位置解析到分支文件末行 | 自动化（spike: TestSpikeV2AppendFsyncDurability，DEVELOP 重述为正式单测） |

---

# AC-0002: rewind / navigate / edit

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-N-1 | 会话含 3 条 message | 1. 发送 rewind ingress（无 summarize），targetId=user2 | 仅 manifest 被原子重写（HEAD 移动）；records 文件零写入；egress 推送合成 leaf 事件（形状 `{type:"leaf", targetId, ...}`） | 自动化（v2 ingress 单测） |
| AC-0002-N-2 | 同上，summarize=true | 1. 发送 rewind ingress | 顺序：新分支文件创建且首条为 branch_summary record → manifest 注册分支并移动 HEAD → egress 依次推送 leaf 与 branch_summary 事件（时序与现状一致） | 自动化（v2 ingress 单测） |
| AC-0002-N-3 | 会话含多条消息 | 1. 发送 navigate ingress | 仅 manifest HEAD 移动；不写任何 record | 自动化（v2 ingress 单测） |
| AC-0002-N-4 | 会话含 user 消息 U | 1. 发送 edit ingress，targetId=U | HEAD 移动到 U 的前驱位置；egress 推送含 U 原内容的 edit 事件 | 自动化（v2 ingress 单测） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-B-1 | rewind 目标为会话首条 user 消息 | 1. 发送 rewind ingress | HEAD 置为 `{branch: "main", recordId: ""}`（空串 = 分支起点哨兵）；后续投影为空 | 自动化（v2 存储层单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-E-1 | rewind 的 targetId 不存在 | 1. 发送 rewind ingress | 返回 "entry not found" 错误；manifest 不变 | 自动化（v2 ingress 单测） |
| AC-0002-E-2 | rewind 目标不是 user 撰写的文本消息 | 1. 发送 rewind ingress | 返回 "not a rewindable user message" 错误；manifest 不变 | 自动化（v2 ingress 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-F-1 | rewind+summarize 时摘要生成失败 | 1. 发送 rewind ingress | 跳过摘要（kernel.log 记录原因）；HEAD 移动仍完成；不产生分支文件 | 自动化（v2 ingress 单测） |

---

# AC-0003: 隐式分叉与分支注册

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-N-1 | HEAD 停在历史位置（rewind 后） | 1. 追加新 user message | 顺序：新分支文件创建 → manifest 注册 `{parentBranch, parentRecordId}` 并移动 HEAD → record 追加到新分支；旧分支文件不变 | 自动化（v2 存储层单测） |
| AC-0003-N-2 | 会话含多个已注册分支 | 1. 构建 TreeNodes | 树结构 = branches 注册表派生：分支内 parentId 为前一条 record，分支首条 parentId 为 parentRecordId；输出 schema 与现状一致 | 自动化（AR-005 协议断言） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-B-1 | HEAD 指向已注册的空分支文件（尚无任何 record） | 1. 重新打开会话 | 活跃位置回退到注册表分叉点（parentBranch + parentRecordId），不报错 | 自动化（spike: TestSpikeV2HeadRecoveryRules 4c，DEVELOP 重述） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-E-1 | records/ 下存在未注册的分支文件（孤儿） | 1. 重新打开会话 | 孤儿文件不参与任何投影与树构建；HEAD 不被其劫持 | 自动化（spike: TestSpikeV2OrphanBranchFileIgnored，DEVELOP 重述） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-F-1 | rewind 双写中途崩溃（分支文件已建、manifest 未更新） | 1. 重新打开会话 | HEAD 仍在旧分支；孤儿文件被忽略，会话可继续写入 | 自动化（spike: TestSpikeV2OrphanBranchFileIgnored，DEVELOP 重述） |
| AC-0003-F-2 | manifest 的 HEAD.branch 指向已注册但文件被删除的分支 | 1. 重新打开会话 | 返回明确错误并列出已注册可用分支，不静默回退 | 自动化（spike: TestSpikeV2HeadRecoveryRules 4d，DEVELOP 重述） |

---

# AC-0004: fork

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-N-1 | 会话含多条 record 及多个分支 | 1. 发送 fork ingress | 新会话目录创建；active path 复制到 records/main.jsonl（其他分支不复制）；recordId 保持不变；manifest 写入 lineage `{parentSession, atRecordId}`；egress fork 事件含恒等 idMap | 自动化（v2 fork 单测） |
| AC-0004-N-2 | fork 完成 | 1. 在新会话追加消息；2. 检查源会话 | 新会话独立演进；源会话 records 与 manifest 均无变化 | 自动化（v2 fork 单测） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-B-1 | fork 时 HEAD 停在历史位置（非分支末尾） | 1. 发送 fork ingress | 复制到 HEAD.recordId 截断点为止的路径，不含其后 record | 自动化（v2 fork 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-E-1 | 空会话（main 无任何 record） | 1. 发送 fork ingress | 返回 "cannot fork empty session" 错误 | 自动化（v2 fork 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-F-1 | 复制中途失败（如磁盘写错误） | 1. 发送 fork ingress | 返回错误；源会话不受影响；半成品新会话目录不注册为可用会话 | Agent 判定 |

---

# AC-0005: 模型状态折叠与恢复

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-N-1 | 路径上存在 model_change / model_options_change record | 1. 构建模型请求 | RuntimeState 沿 active path（跨分支拼接）折叠：模型取路径上最后一次 model_change，options 按非零覆盖逐字段合并 | 自动化（v2 投影单测） |
| AC-0005-N-2 | rewind 跨过 model_change 分叉点 | 1. 构建模型请求 | 被 rewind 掉的分支上的 model_change 不参与折叠 | 自动化（v2 投影单测） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-B-1 | HEAD.recordId 为 null | 1. 重新打开会话 | 活跃位置取 HEAD.branch 文件末行 | 自动化（spike: TestSpikeV2HeadRecoveryRules 4b，DEVELOP 重述） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-E-1 | HEAD.recordId 在分支文件中不存在 | 1. 重新打开会话 | 截断到分支末尾并在 kernel.log 记录告警，会话可继续使用 | 自动化（spike: TestSpikeV2HeadRecoveryRules 4a，DEVELOP 重述） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-F-1 | 分支文件末行撕裂（截断的半行 JSON） | 1. 重新打开会话 | 撕裂末行被丢弃，其余 record 完好；不报错 | 自动化（spike: TestSpikeV2TornTailAndMidCorruption，DEVELOP 重述） |
| AC-0005-F-2 | 分支文件中段损坏 | 1. 重新打开会话 | 返回含行号的 corrupted JSON 错误，会话不打开 | 自动化（spike: TestSpikeV2TornTailAndMidCorruption，DEVELOP 重述） |

---

# AC-0006: egress 协议兼容（AR-005）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-N-1 | v2 存储会话 | 1. 依次发送 rewind（summarize=true）、navigate、session_info、configure ingress | 客户端收到的事件类型、字段、顺序与现状（events.jsonl 模型）逐字节等价：leaf → branch_summary（rewind 时，非首次 append 时）、leaf、session_info、model_change | 自动化（复用现有 engine_test 协议断言集） |
| AC-0006-N-2 | v2 存储会话含分支 | 1. 请求 tree egress | TreeNodes 输出 schema 至少包含现状字段（id/type/parentId/children/active/activePath/preview/metadata/role/rewindable），与现状一致 | 自动化（复用 TestTreeNodesUsesStableSchema 断言） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-B-1 | 会话从未 rewind（单分支 main） | 1. 请求历史回放与 tree | 输出与现状单分支会话等价，无额外分支节点 | 自动化（协议断言） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-E-1 | 旧布局（version 2 + events.jsonl）会话 | 1. 以 v2 二进制打开 | 返回 "unsupported session layout version" 错误，不尝试迁移 | 自动化（workspace 版本校验单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-F-1 | manifest.json 损坏（非原子写完成的残件） | 1. 打开会话 | 返回明确 manifest 解析错误；records 数据不被改写 | 自动化（v2 存储层单测） |
