## Plan 04：BL-0003 fork lineage 语义修正 + BL-0006 诊断日志收缩 + permission 桥接

- **状态**：in_progress
- **容器**：0007-acp-migration
- **对应 backlog**：BL-0003（lineage 写 session id）、BL-0006（诊断收缩）、BL-0007 部分（permission 桥接）

## 目标

1. **BL-0003**：fork 时 lineage.parentSession 写 session id（UUID）而非绝对路径（interface-0001 §12 注：遗留绝对路径仅展示用）
2. **BL-0006**：按 ADR-0004 删除工具/MCP 的 stream/history 写入代码；model-stream 仅 RELAY_KERNEL_DEBUG=1 时产出；private/ 路径收敛为 private/{tools,mcps}/<name>/
3. **permission 桥接**：PreToolUse hook 经 Conn.SendClientRequest 向 client 发 session/request_permission，等待应答（approved/rejected）

## 契约依据

- ADR-0003（session/request_permission 语义 §9.2）
- ADR-0004（诊断政策：删 tool/MCP stream+history、model-stream opt-in、private/ 收敛）
- interface-0001 §9（request_permission 字段与应答形状）
- AC-0003 的 AC-0008（permission 桥接四场景）

## 步骤

1. **BL-0003**：`internal/session/fork.go` 的 ForkSession 中 SetLineage 调用改为 `hostSessionID`（UUID）→ 搜索 `internal/contracts/record.go` 的 Lineage 结构确认字段
2. **BL-0006**：
   - 删 `internal/session/tools.go` 的 ToolKernel* 流/历史写入逻辑（保留工具执行的核心逻辑）
   - 删 `internal/session/mcp.go` 的 MCPKernel* 流/历史写入
   - 删 `internal/session/workspace.go` 的旧 private/ 路径并改为 `private/{tools,mcps}/<name>/`
   - `internal/llm/client.go` 或 model-stream 写入处：仅 RELAY_KERNEL_DEBUG=1 时写
3. **permission 桥接**：
   - `internal/acp/turn.go`：TurnDriver 加 `SetPermissionHook(onAsk func(...) (decision, error))` 方法
   - `cmd/relay/acp_turn.go`：实现 hook——在 PreToolUse 时调 Conn.SendClientRequest("session/request_permission", {toolCall})，等待应答（approved → 继续；其他 → rejected）
   - 注册 hook 在 engine Init 后（provider.openLocked）
4. 单测：lineage 单测（storage）、permission 单测（stub hook + 往返）
5. e2e：fork lineage 验证（AC-0002 fork 场景）、permission 往返（AC-0008）

## 验收

- AC-0008 四场景 [PASS]
- BL-0003 验证：fork 产出的 session manifest 的 lineage.parentSession 为 UUID 非绝对路径
- BL-0006 验证：tool/MCP 不再写 stream/history；RELAY_KERNEL_DEBUG=0 时 model-stream 不产出；private/ 路径符合新命名
- `make test`、`go vet`、gofmt 干净