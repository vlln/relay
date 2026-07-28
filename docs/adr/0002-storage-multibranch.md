---
title: ADR-0002 会话存储模型 v2：多分支目录
description: 会话存储从单文件 events.jsonl（数据与指针/状态混存）迁移到多分支目录模型：records/ 纯数据 + manifest.json 管 HEAD/分支注册表/可变状态，record schema 类型化。
type: adr
status: accepted
created: 2026-07-28T08:25:00Z
---

# ADR-0002: 会话存储模型 v2 —— 多分支目录（records 纯数据 + manifest 指针）

关联 backlog：BL-0001。关联 Spec：[0001-relay](../spec/0001-relay.md)。替代：[docs/design/04a-events-jsonl-contract.md](../design/04a-events-jsonl-contract.md)（本 ADR accepted 后标记 superseded）。

---

## 背景

当前会话存储是单文件 `<sessionDir>/events.jsonl`：append-only，树结构靠每条 entry 的 `parentId` 推断，"当前在哪"靠 `leaf` 指针事件表达。调研（见 [relay-v2-research.md](../relay-v2-research.md)）确认三个结构性问题：

1. **数据与操作/状态混存**：`leaf`（rewind 指针）、`session_info`（会话名）不承载对话数据，却与 `message` 混在同一文件。`leaf` 甚至不参与上下文投影，只改变"从哪开始投影"。
2. **树在磁盘上不存在**：分支结构由 `parentId` 链 + `leaf` 事件重放推断，无法从目录布局直接看到"这个会话有几个分支"。
3. **schema 无类型化**：全部 event 是 `map[string]any` + 字符串常量，type 判断散布在 storage/session 四五个文件，契约靠文档和测试钉住。

harness-adapter 项目的演进提供了直接参照：其 ADR-0005（一切分叉产新 session）因"树在磁盘上不存在、HEAD 靠启发式猜测"被 ADR-0006 推翻；ADR-0006 落地的模型（session 内多分支目录 + manifest 显式 HEAD）受 relay 的 events.jsonl 启发，但刻意不复制"控制混入数据层"的做法。本 ADR 将该模型引入 relay。

---

## 决策内容

### 磁盘布局 v2（sessionLayoutVersion 2 → 3）

```
<sessionDir>/
├── session.json            # 布局元数据（保留，version 升 3）
├── manifest.json           # 新：会话级元数据与指针，原子写（复用 storage.AtomicWriteJSON）
├── records/
│   ├── main.jsonl          # 纯数据 record，行序即序，append + fsync
│   └── <branch>.jsonl      # rewind/分叉产生的新分支（仅存分叉点之后的 record）
├── kernel/ ...             # 诊断文件（不动）
├── private/ shared/ profile/ ...  # 不动
└── events.jsonl            # 废弃
```

### manifest.json 字段

| 字段 | 类型 | 说明 |
|------|------|------|
| `sessionId` | string | 会话 UUID（= 目录名） |
| `createdAt` | string | RFC3339Nano |
| `cwd` | string | 创建时工作目录 |
| `name` | string, 可选 | 会话名（原 `session_info` 事件） |
| `lineage` | object, 可选 | `{parentSession, atRecordId}`，fork 来源元信息，无结构依赖 |
| `HEAD` | object | `{branch, recordId}`，当前活跃位置。`recordId` 三态：`null` = 未显式指定（恢复时取分支文件末行，热路径常态）；`""`（空串）= 分支起点（该分支首条 record 之前，沿分支投影为空）；其他 = 指定 record |
| `branches` | object | `{<branchName>: {parentBranch, parentRecordId}}`，`main` 恒在 |

### Record schema（类型化）

record 以 Go struct 定义（`internal/contracts`），共同字段 `{id, type, timestamp}`，**删除 parentId**——分支内行序即序。保留 5 种 record type：

| record type | 字段 | 保留理由 |
|---|---|---|
| `message` | `message{role, content, model?, usage?, stopReason?, responseId?, cacheUsage?, diagnostics?, errorMessage?}` | 对话数据本体 |
| `compaction` | `summary, firstKeptEntryId, tokensBefore, messageCountBefore, model?, details?` | 参与路径投影（`firstKeptEntryId` 引用同会话 recordId） |
| `branch_summary` | `summary, fromId, details?` | 参与路径投影；写为新分支文件的首条 record |
| `model_change` | `model, contextWindow?` | RuntimeState 沿路径折叠，属路径上状态数据 |
| `model_options_change` | `options` | 同上 |

移出 record 流的三类：`session` header → manifest 字段；`leaf` → 消除（HEAD + branches 注册表表达）；`session_info` → manifest.name。

### 操作语义

- **消息 append**：追加到 HEAD.branch 文件 + fsync。HEAD.recordId 不随消息持久化（恢复时取分支文件末行），每条消息仍是单文件写入，与现状原子性一致。
- **rewind（无 summarize）/ navigate / edit**：仅原子写 manifest（HEAD 移动），不写任何 record。HEAD.recordId 指向目标 record；rewind 到分支首条 user 消息时 recordId 置空串（分支起点哨兵，见规则 4）。
- **rewind + summarize**：① 生成旧分支摘要；② 创建新分支文件，首条写 `branch_summary`；③ manifest 注册 `{parentBranch, parentRecordId}` 并移动 HEAD；④ egress 按现状时序依次推送合成 leaf 事件与 branch_summary 事件。写序固定为「分支文件 → manifest」，中途崩溃只留未注册孤儿文件，恢复时忽略。
- **rewind 后首次 append 发生隐式分叉**（非 summarize 情形，HEAD 停在历史位置而要写入新消息）：① 创建 `records/<new>.jsonl`；② manifest 注册 `{parentBranch, parentRecordId}` 并移动 HEAD；③ 追加新 record。
- **fork**：复制 active path 到新 session 的 `records/main.jsonl`，recordId 保持不变（id 空间为 session 级），`ForkResult.IDMap` 返回恒等映射以保持 egress 协议兼容；lineage 写入新 session manifest。
- **旧 session 兼容**：不做。`sessionLayoutVersion` 升 3，旧布局（version 2 + events.jsonl）打开时报错作废。当前内部开发阶段，无生产会话需要迁移。

### 崩溃一致性规则

1. 单 record 写：`AppendJSONLFsync`（现状不变），撕裂末行由 `ReadJSONLTearSafe` 容忍，中段损坏 fatal。
2. manifest 写：`AtomicWriteJSON`（temp + fsync + rename），任意时刻 manifest 要么完整旧版要么完整新版。
3. rewind 双写顺序固定为「分支文件 → manifest」；崩溃产生未注册分支文件，加载时忽略并可清理。
4. 恢复时不一致处理：HEAD.branch 文件缺失 → 报错并列出已注册可用分支；HEAD.recordId 为空串 → 分支起点（该分支首条 record 之前，沿分支投影为空）；HEAD.recordId 在分支文件中找不到 → 截断到该分支末尾并记 kernel.log；HEAD.recordId 为 null → 取分支文件末行；分支文件为空（新建分支尚未 append）→ 活跃位置即注册表中的分叉点（parentBranch + parentRecordId）。
5. 未注册的分支文件（rewind 双写中途崩溃的孤儿）不参与任何投影与树构建，加载时忽略，可安全清理。

### 协议兼容（kernel → 客户端 egress 形状不变）

- rewind / navigate / edit 的 trajectory 事件：内存合成 `{type:"leaf", targetId, ...}` 推送，不落盘。
- edit 的专属 egress 事件（含 `entryId` / `parentId` / `content`）按现状形状保留推送。
- rewind + summarize 的 branch_summary trajectory 事件：摘要落盘为新分支首条 record 后按现状时序推送（leaf 事件之后），事件形状与现状一致。
- `session_info` trajectory 事件：manifest.name 变更时内存合成推送。
- `TreeNodes`：从 branches 注册表 + records 派生（分支内 parentId = 前一条 record；分支首条 parentId = parentRecordId），输出 schema 与现状一致。
- `Entries()` / `EmitHistoryRange` / `renderAssistantDelta` / `modelMetadata`：改走 active path 投影（沿 parentBranch 链回溯、在 parentRecordId 截断拼接），对外形状不变。

---

## 备选方案

### 方案 A：多分支目录（本决策）

- 优点：数据纯净（records 无任何指针/操作痕迹）；树真实存在于磁盘；HEAD 显式；单消息写路径与现状同为单文件 fsync，崩溃一致性免费；与 harness-adapter ADR-0006 同源，两边模型可互相对照演进。
- 缺点：存储层重写 + 测试面迁移量大；egress 需合成事件维持协议；引入第二个持久化文件（manifest），双写顺序需纪律。

### 方案 B：最小分离（保留单 events.jsonl，状态事件移到 state.json）

- 优点：改动面小，恢复逻辑基本不变。
- 缺点：树仍靠 parentId 推断，磁盘上看不到分支；纯净度只改一半；同样引入双文件一致性问题，收益却有限。

### 方案 C：不动存储，仅类型化 schema

- 优点：零迁移成本。
- 缺点：数据/操作混存与树不可见两个结构性问题原样保留，类型化反而把现状模型钉得更死。

### 方案 D：一切分叉产新 session（harness-adapter ADR-0005 线性模型）

- 优点：session 内绝对线性，record 最纯；无需 session 内分支机制。
- 缺点（该模型在 harness-adapter 实现中暴露并被其 ADR-0006 推翻的三条根本缺陷，此处自足陈述）：
  1. **树在磁盘上不存在**：分支只是 manifest lineage 元信息，`ls` 看不到分支结构；
  2. **删源即断**：rewind session 只存后缀，共享前缀沿跨 session 回链拼接，源 session 删除后路径断裂；
  3. **HEAD 靠启发式**：当前位置藏在派生索引里按时间戳猜测，不是显式持久化状态。
  对 relay 另有第四条：relay 是**活写系统**（rewind 后要继续 append 新消息），跨 session 拼接路径使写路径与恢复语义复杂化——harness-adapter 是只读投影，可以容忍，relay 不能。不采用。

---

## 选择理由

方案 A 是唯一同时解决三个结构性问题（混存、树不可见、无类型化）且不在崩溃一致性上付新增成本的方案。关键洞察：HEAD.recordId 派生自分支文件末行，因此每条消息的热写路径不需要碰 manifest——双文件一致性问题被压缩到 rewind 一个低频操作上，且固定写序即可兜底。方案 B/C 都只解决类型化或只解决混存；方案 D 的线性 session 模型在活写场景下会让每次 rewind 都产生跨 session 依赖，恢复与删除语义不可控（见其缺点四条），且 HEAD 无显式表达，已被实践否决。

---

## 验证

本 ADR 含崩溃一致性声明，需最小验证代码确认写序与恢复规则成立。验证分支 `spike/storage-v2-recovery`（从 develop 拉出，保留不合并）。

| 验证项 | 复现步骤 | 结论 | 经验 | 验证 Branch |
|--------|---------|------|------|------------|
| append 单文件 fsync 崩溃安全 | `go test ./internal/storage/ -run TestSpikeV2AppendFsyncDurability`：AppendJSONLFsync 写 4 条 record 后重开读取 | 可行 | 全部 record 完好有序，HEAD 解析到末行 r4 | spike/storage-v2-recovery |
| rewind 双写中途崩溃 | `go test ./internal/storage/ -run TestSpikeV2OrphanBranchFileIgnored`：建 orphan 分支文件（含 branch_summary）但不更新 manifest，恢复 | 可行 | 孤儿文件被识别并排除，HEAD 未被劫持（仍在 main/r2） | spike/storage-v2-recovery |
| 撕裂尾容忍 / 中段损坏报错 | `go test ./internal/storage/ -run TestSpikeV2TornTailAndMidCorruption` | 可行 | 截断末行被丢弃仅留 1 条；中段损坏返回错误 | spike/storage-v2-recovery |
| HEAD 恢复规则五分支 | `go test ./internal/storage/ -run TestSpikeV2HeadRecoveryRules`：recordId 缺失截断+告警 / null 取末行 / 空串=分支起点 / 空分支回退分叉点 / branch 文件缺失 fatal | 可行 | 五分支行为与规则 4-5 逐条吻合 | spike/storage-v2-recovery |

验证环境：Go 1.26.1，darwin/arm64。验证代码为恢复算法原型（非生产实现），位于 spike 分支 `internal/storage/spike_v2_recovery_test.go`，4 个测试全部通过。单条 record 的 fsync 持久性沿用生产原语 `AppendJSONLFsync`（现状 events.jsonl 同款写路径），撕裂场景由上表第三项覆盖。

---

## 后果

### 正面

- records.jsonl 成为纯数据流，任何消费方无需过滤指针/状态事件即可直接读取。
- 分支结构在磁盘上真实存在（每分支一个文件 + manifest 注册表），可直接 `ls records/` 查看。
- record schema 类型化，字段契约由 Go struct 编译期保证。
- HEAD/会话名等可变状态收敛到 manifest 一处，不再靠事件重放推断。

### 负面

- `internal/storage/eventlog.go` 重写，`internal/session` 六个文件适配，测试面（尤其 engine_test.go）迁移量大。
- egress 需为 rewind/session_info 合成内存事件，协议兼容层成为新的长期责任。
- manifest 引入第二持久化文件，双写顺序（AR-003）成为永久纪律。
- 旧布局会话作废（内部开发阶段可接受）。

---

## 约束范围

- 模块：storage（record/manifest 读写与恢复）、session（workspace 布局、ingress handlers、projector、recorder、compaction、fork、engine）、cmd/relay（会话列表 stat）。
- 数据实体：Session、Branch、Record、HEAD（Spec 0001 数据模型章节同步修订）。
- 不受影响：kernel/ 诊断文件、model-stream、tool/MCP 的 stream/history 存储（继续使用 AppendOnlyRecordStore）、profile 体系、ipc。

---

## 约束规则

| 规则编号 | 规则 | 适用范围 | 违反时如何检出 |
|----------|------|---------|--------------|
| AR-001 | records/*.jsonl 只允许出现 5 种 record type（message / compaction / branch_summary / model_change / model_options_change），禁止任何指针或操作痕迹字段（parentId、targetId、name 等） | storage 全部写路径 | 单元测试遍历写出的 record 断言 type 集合与字段白名单；code review |
| AR-002 | record 公共字段仅 `{id, type, timestamp}`，由 contracts 包的类型化 struct 定义，禁止 `map[string]any` 构造 record | storage / contracts | 编译期（struct 类型）；grep 检查 storage 包无 `map[string]any` record 构造 |
| AR-003 | rewind 分叉的双写顺序固定为「分支文件 → manifest」，禁止反序 | storage rewind/分叉路径 | 单元测试模拟中途崩溃断言恢复行为；code review |
| AR-004 | HEAD.recordId 不随消息 append 持久化；恢复时 recordId 缺失或找不到按「截断到分支末尾」处理 | storage 写/恢复路径 | 单元测试覆盖恢复规则四种分支 |
| AR-005 | egress 协议形状与时序不变：rewind/session_info 以合成事件推送；rewind+summarize 的 branch_summary 事件在 rewind 时推送（leaf 事件之后），不推迟到首次 append；TreeNodes 输出 schema 不变 | session egress 兼容层 | engine_test 协议断言（复用现有断言集） |

---

## 修订记录

| 日期 | 修订内容 | 修订原因 |
|------|---------|----------|
| 2026-07-28 | 初稿；独立审查后修订：方案 D 论证自足化、rewind+summarize 的 branch_summary 落盘/推送时序、空分支文件恢复规则（规则 4-5） | BL-0001 DESIGN；审查意见 4 条 |
