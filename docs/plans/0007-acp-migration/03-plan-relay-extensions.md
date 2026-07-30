## Plan 03：`_relay/*` 扩展方法 + permission 桥接

- **状态**：in_progress
- **容器**：0007-acp-migration
- **对应 backlog**：BL-0007（relay 扩展五方法 + permission 桥接）

## 目标

1. 实现 `_relay/rewind` / `_relay/navigate` / `_relay/edit` / `_relay/tree` / `_relay/fork` 五个扩展方法（interface-0001 §10–§11）
2. 实现 `session/request_permission` 反向请求桥接（PreToolUse hook ask → agent→client request，§9）

## 契约依据

- interface-0001 §10.1–10.5（_relay/rewind/navigate/edit/tree/fork）、§11.2（branch_summary）、§10.6（_relay/compaction notification——已在 Plan 02 sink 实现）、§9（request_permission）
- AC-0003 的 AC-0007（_relay/* 五方法）、AC-0008（permission 桥接）

## 架构决策

1. **复用内核 Ingress 通道**：五方法经 IngressEvent（IngressTypeRewind/Navigate/Edit/Tree/Fork）推入内核 input channel，等待 ready/error 帧完成，读取内核 emit 的 trajectory 事件与响应数据
2. **Head 解析**：SessionStore 加 `Head()` 方法暴露当前 HEAD 的 branch + recordId（manifest 内部字段，此前未导出）；rewind/navigate/edit 响应共用此口径
3. **tree 不变体**：tree 方法豁免 busy 门禁（interface-0001 §10.5 注：turn 中可调用，不改变状态）；直接调用 EventLog.TreeNodes() + ActiveLeafID()
4. **permission 桥接**：TurnDriver 接口加 `SetPermissionHook` 方法；驱动在 PreToolUse hook 调用时通过 Conn.SendClientRequest 向 client 发 `session/request_permission`，等待应答（approved/rejected/rejected_forever）；应答结果返回给内核 hook 流程
5. **rewind summarize**：内核 handleRewind 已支持 summarize 标志（RewindLeafForUserMessage + 可选 SummarizeBranch + CreateBranchWithSummary）；ACP 侧透传 targetId + summarize 布尔

## 步骤

1. `internal/storage/store_v2.go`：加 `Head() (branch, recordID string)` 方法
2. `internal/acp/extensions.go`：TurnDriver 接口加五方法 + SetPermissionHook；Server 加 handler 分发
3. `cmd/relay/acp_turn.go`：驱动实现五方法（经 input channel，等待 ready + 解析 trajectory 事件）；tree 同步调用不占 channel
4. `cmd/relay/acp_turn.go`：permission 桥接（PreToolUse hook → Conn.SendClientRequest → 等待 client 应答 → 返回决策）
5. 单测：rewind/navigate/edit/tree/fork 正常+边界+异常+失败（AC-0007 全场景）；permission 请求/批准/拒绝（AC-0008）
6. e2e：rewind（含 branch_summary）、navigate、tree、fork、permission 往返

## 验收

- AC-0007/0008 全部场景 [PASS]
- `make test`、`go vet`、gofmt 干净
- busy 门禁：reewind/navigate/edit/fork 在 turn 中 → -32003；tree 豁免