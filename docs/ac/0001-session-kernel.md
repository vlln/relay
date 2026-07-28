---
title: AC-0001 会话内核验收标准
description: 覆盖 session/storage 模块的验收标准：会话创建与加载、对话追加与投影、rewind/navigate/edit、fork、模型配置变更、compaction。
type: ac
status: superseded
created: 2026-07-28T08:25:00Z
---

会话内核（session / storage 模块）验收标准。AC 是测试的唯一权威依据。本文件描述接入 devloop 时的**现状行为契约**（events.jsonl 存储模型）。

**已作废**：存储模型 v2 已实施完成（[ADR-0002](../adr/0002-storage-multibranch.md)，BL-0001，session layout version 3）。本文件中与存储机制耦合的全部场景（AC-0001 事件日志初始化与恢复、AC-0002 追加与投影、AC-0003 rewind/navigate/edit、AC-0004 fork、AC-0005 模型配置变更落盘、AC-0006 compaction 落盘）均由 [0002-session-storage-v2](0002-session-storage-v2.md) 取代为权威；egress 协议层行为经合成事件保持等价，由 AC-0002 的 AC-0006 组覆盖。本文件保留为 v1 历史契约留档，不再作为测试依据。

验证方式：自动化 = 对应 go test 测试函数断言；Agent 判定 = 语义判断。

---

# AC-0001: 会话创建与加载

验证 workspace 布局创建、profile 绑定、事件日志初始化与恢复。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-N-1 | 存在有效 profile 目录 | 1. 以该 profile 创建新会话（NewWorkspace + NewKernelEventLog） | 会话目录下创建 session.json（version=2、createdAt、effectiveProfileHash）、events.jsonl（首行为 session header）、kernel/、private/、shared/；profile 符号链接指向源 profile | 自动化（TestNewWorkspaceCreatesSessionMetadataAndRootEventLogPath） |
| AC-0001-N-2 | 已存在的会话目录，profile symlink 被删除 | 1. 以空 profile 路径重新打开会话 | 从 session.json 的 effectiveProfileHash 恢复绑定，加载成功不返回错误，events.jsonl 事件全部可读 | 自动化（TestNewWorkspaceResumesProfileFromSessionMetadataWithoutSymlink、TestNewWorkspaceResumesProfileByHashFromCacheRoot） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-B-1 | events.jsonl 存在但最后一行写入不完整（撕裂尾） | 1. 打开会话加载事件日志 | 撕裂末行被丢弃，其余 entry 正常加载，不报错 | 自动化（eventlog 加载路径，ReadJSONLTearSafe） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-E-1 | session.json 中 effectiveProfile 路径与 hash 不一致 | 1. 打开会话 | 返回明确错误（path does not match hash），不崩溃 | 自动化（TestNewWorkspaceRejectsEffectiveProfilePathHashMismatch） |
| AC-0001-E-2 | session.json 的 version 不等于当前 sessionLayoutVersion | 1. 打开会话 | 返回 "unsupported session layout version" 错误 | 自动化（workspace metadata 校验路径） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-F-1 | events.jsonl 中段某行 JSON 损坏（非末行） | 1. 打开会话加载事件日志 | 返回含行号的 corrupted JSON 错误，会话不打开 | 自动化（ReadJSONLTearSafe 中段损坏分支） |
| AC-0001-F-2 | session.json 存在但 effectiveProfileHash 指向的 profile 目录已被删除 | 1. 打开会话 | 返回 "effective profile directory not found" 错误 | 自动化（bindProfileFromExistingMetadata 错误路径） |

---

# AC-0002: 对话追加与上下文投影

验证 message 事件 append、active path 投影为 LLM 上下文。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-N-1 | 空会话 | 1. 追加 user 消息；2. 追加 assistant 消息 | 两条 message 事件按序写入 events.jsonl 并 fsync；parentId 链为 user → assistant；activeLeafID 指向 assistant 消息 | 自动化（TestRunOneIngressEmitsPersistedAssistantMessage） |
| AC-0002-N-2 | 会话含多条消息且存在 compaction 事件 | 1. 构建模型请求（BuildModelRequest） | 最新 compaction 的 summary 渲染为 handoff 前置 user 消息，路径截断到 firstKeptEntryId 起 | 自动化（TestMessagesForContextAppliesLatestCompaction、TestMessagesForContextUsesPersistedCompactionHandoffTemplate） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-B-1 | 空会话（无任何 message） | 1. 构建模型请求 | 消息列表为空（仅 system + RunContext），不报错 | 自动化（projector 空路径投影） |
| AC-0002-B-2 | assistant 消息 stopReason=aborted 且 content 为空 blocks | 1. 构建模型请求 | 该空 aborted 消息被跳过，不出现在投影中 | 自动化（TestRunStdinWorkerLoopJSONPromptAfterAbortDoesNotProjectEmptyAssistant） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-E-1 | entry 的 message 字段缺失 role 或 content | 1. 构建模型请求 | 该 entry 被跳过，不影响其余消息投影 | 自动化（MessagesForContextWithHandoff 过滤分支） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-F-1 | profile 的 system.md 读取失败（非不存在） | 1. 构建模型请求 | 返回包装错误（read system file），不发送残缺请求 | 自动化（BuildModelRequest 错误路径） |

---

# AC-0003: rewind / navigate / edit

验证 leaf 指针移动与分支投影切换。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-N-1 | 会话含 3 条消息（user1 → assistant1 → user2） | 1. 发送 rewind ingress，targetId=user2 | activeLeafID 变为 assistant1（user2 的 parentId）；写入一条 leaf 事件；后续投影只含 user1/assistant1 | 自动化（TestRewindToUserMessageRestoresStateBeforeThatUserMessage、TestSetLeafCreatesBranchAndContextUsesActivePath） |
| AC-0003-N-2 | 会话已 rewind 到历史节点 | 1. 追加新 user 消息 | 新消息 parentId 指向当前 active leaf，形成新分支；投影切换到新分支 | 自动化（TestSetLeafCreatesBranchAndContextUsesActivePath） |
| AC-0003-N-3 | 会话含多条消息 | 1. 发送 navigate ingress，targetId=任意 entry | activeLeafID 变为 targetId；写入 leaf 事件 | 自动化（TestRunStdinWorkerLoopJSONNavigateSetsActiveLeafToTarget） |
| AC-0003-N-4 | rewind 时 summarize=true 且旧叶与新叶不同 | 1. 发送 rewind ingress | 先写 leaf 事件，再将旧分支摘要写为 branch_summary 事件并注入后续投影 | 自动化（TestRunStdinWorkerLoopJSONRewindWithBranchSummary、TestSummarizeBranchUsesCommonAncestorSegment） |
| AC-0003-N-5 | 会话含 user 消息 U | 1. 发送 edit ingress，targetId=U | activeLeafID 移动到 U 的 parentId；egress 推送含 U 原内容的 edit 事件供客户端重填 | 自动化（TestRunStdinWorkerLoopJSONEditUserMessage） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-B-1 | rewind 目标为会话首条 user 消息 | 1. 发送 rewind ingress | activeLeafID 变为空（parentId=nil），投影为空 | 自动化（rewind 到根路径） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-E-1 | rewind 的 targetId 不存在 | 1. 发送 rewind ingress | 返回 "entry not found" 错误，activeLeafID 不变 | 自动化（RewindLeafForUserMessage 错误分支） |
| AC-0003-E-2 | rewind 目标不是 user 撰写的文本消息（如 assistant 消息或 tool_result） | 1. 发送 rewind ingress | 返回 "not a rewindable user message" 错误，activeLeafID 不变 | 自动化（TestTreeNodesOnlyUserAuthoredTextIsRewindable 及 rewind 校验分支） |
| AC-0003-E-3 | edit 目标不是 user 消息 | 1. 发送 edit ingress | 返回 "not a user message" 错误 | 自动化（handleEdit 校验分支） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-F-1 | rewind summarize 时摘要生成失败（模型不可用） | 1. 发送 rewind ingress（summarize=true） | 跳过摘要（kernel.log 记录原因），leaf 移动仍完成 | 自动化（handleRewind 摘要失败降级路径） |

---

# AC-0004: fork

验证从当前会话派生独立新会话。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-N-1 | 会话含多条消息及分支 | 1. 发送 fork ingress | 新会话目录创建；events.jsonl 只含 active path 上的事件（分支不复制）；id 全部重新生成且 parentId/firstKeptEntryId/fromId 按 idMap 重映射；header 含 parentSession 与 forkedFromEntryId | 自动化（TestRunStdinWorkerLoopJSONForkCreatesIndependentSession、TestCopyPathToCopiesOnlyRequestedPathWithNewIDs） |
| AC-0004-N-2 | fork 完成 | 1. 在新会话追加消息；2. 检查源会话 | 新会话独立演进，源会话 events.jsonl 无变化 | 自动化（TestRunStdinWorkerLoopJSONForkCreatesIndependentSession） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-B-1 | fork 时未指定 targetID | 1. 发送 fork ingress | 默认以当前 active leaf 为分叉点 | 自动化（ForkSession 默认 target 分支） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-E-1 | 空会话（无任何 entry） | 1. 发送 fork ingress | 返回 "cannot fork empty session" 错误 | 自动化（ForkSession 空会话分支） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-F-1 | 新会话目录创建成功但事件复制中途失败 | 1. 发送 fork ingress | 返回错误，源会话不受影响 | Agent 判定（CopyPathTo 错误传播路径） |

---

# AC-0005: 模型配置变更

验证 model_change / model_options_change 沿 active path 折叠进 RuntimeState。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-N-1 | 会话运行中 | 1. 发送 configure ingress，model=X | 写入 model_change 事件（含 model 与 contextWindow）；后续构建的模型请求使用模型 X | 自动化（TestRunStdinWorkerLoopJSONRuntimeStateChangesAffectProviderRequest、TestRuntimeStateFollowsActivePath） |
| AC-0005-N-2 | 会话运行中 | 1. 发送 configure ingress，options 含 reasoning.effort | 写入 model_options_change 事件；RuntimeState.Options 合并该覆盖（非零字段覆盖、零字段保留） | 自动化（TestRunStdinWorkerLoopJSONConfigureUpdatesRuntimeState、TestContextProjectorAppliesRuntimeState） |
| AC-0005-N-3 | 路径上有 model_change 后发生 rewind 到变更点之前 | 1. 构建模型请求 | RuntimeState 沿新 active path 折叠，不包含被 rewind 掉的 model_change | 自动化（TestRuntimeStateFollowsActivePath） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-B-1 | options 中某字段为零值（如 MaxTokens=0） | 1. 发送 configure ingress | 零值字段不覆盖既有值，其余字段按非零覆盖规则逐字段合并 | 自动化（mergeModelOptions 分支） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-E-1 | configure ingress 不带 model 且 options 全零 | 1. 发送 configure ingress | 返回 "configure requires at least one configurable field" 错误，不写任何事件 | 自动化（TestRunStdinWorkerLoopJSONConfigureRejectsEmptyChange） |
| AC-0005-E-2 | model_change 的 model 为空白字符串 | 1. 调用 AppendModelChange | 返回 "model must be non-empty" 错误 | 自动化（AppendModelChange 校验分支） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-F-1 | model_options_change 事件中 options 字段损坏（无法反序列化） | 1. 加载会话并折叠 RuntimeState | 该条覆盖被跳过，使用此前有效状态，不崩溃 | 自动化（RuntimeState 容错分支） |

---

# AC-0006: compaction

验证上下文压缩：摘要生成、firstKeptEntryId 截断、branch_summary。

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-N-1 | 会话消息数/token 达到压缩阈值 | 1. 触发 compaction | 先写 compaction 事件（summary、firstKeptEntryId、tokensBefore、messageCountBefore），再继续后续 turn；后续投影以 handoff + firstKeptEntryId 起的路径组成 | 自动化（TestRunOneIngressAppendsCompactionBeforeProviderTurn、TestCompactionUsesPromptFilesAndSerializedConversation） |
| AC-0006-N-2 | 已发生一次 compaction 后又追加新消息 | 1. 再次触发 compaction | 允许再次压缩，生成新的 compaction 事件 | 自动化（TestCompactionCanRunAgainAfterNewMessages） |
| AC-0006-N-3 | PreCompact hook 存在 | 1. 触发 compaction | hook 可覆盖 summary 与 prompt，覆盖结果写入 compaction 事件 | 自动化（TestPreCompactHookCanOverrideSummaryAndPrompt） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-B-1 | 分支摘要内容超过预算 | 1. rewind（summarize=true） | 摘要分块生成后合并，details 记录 chunks 与 truncated | 自动化（TestSummarizeBranchChunksWhenOverBudget） |
| AC-0006-B-2 | 上次 compaction 之后无新消息 | 1. 非 force 触发 compaction | 跳过压缩，不重复写 compaction 事件 | 自动化（hasMessagesAfterLatestCompaction 分支） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-E-1 | compaction 摘要生成失败（模型返回错误） | 1. 触发 compaction | 不写 compaction 事件，turn 继续执行不中断 | 自动化（TestCompactionFailureDoesNotAbortTurn） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-F-1 | 摘要预算计算失败 | 1. 触发 compaction | 不写任何事件，错误被记录，会话数据不变 | 自动化（TestCompactionSummaryBudgetFailureDoesNotWriteEvent） |
