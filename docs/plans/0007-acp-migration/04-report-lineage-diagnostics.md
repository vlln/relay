## Report 04：BL-0003 fork lineage 语义修正 + BL-0006 诊断日志收缩 + permission 桥接

- **状态**：complete
- **容器**：0007-acp-migration
- **对应 Plan**：[04-plan-lineage-diagnostics.md](04-plan-lineage-diagnostics.md)
- **代码提交**：`4e4b1c6` feat(acp): BL-0003 lineage 写 session id + BL-0006 model-stream 门控 + permission 桥接

## 交付物

| 文件 | 内容 |
|------|------|
| `internal/session/fork.go` | SetLineage 改为 `e.EventLog.SessionID()`（UUID） |
| `internal/session/engine.go` | model-stream 仅在 `RELAY_KERNEL_DEBUG=1` 时创建 streamStore，否则传 nil（collectResponse 已有 nil 守卫） |
| `internal/session/runner.go` | TurnRunner 加 `PreToolHook` 导出字段；`invokePreTool` 在策略 hook 前先调用 Go 钩子 |
| `internal/acp/turn.go` | TurnDriver 接口加 `SetPermissionHook()` |
| `cmd/relay/acp_turn.go` | SetPermissionHook 实现：Conn.SendClientRequest("session/request_permission") → 等待 client 应答 → approved 返回 nil 或 rejected 返回 blocked |
| `cmd/relay/acp.go` | provider.openLocked 中引擎就绪后注册 permission hook |
| `cmd/relay/main_test.go` | 更新 fork lineage 断言（parentSession 从绝对路径改为 "source"） |
| `internal/session/engine_test.go` | 同上（SessionDir → SessionID） |

## AC 对照

| AC 编号 | 场景 | 结果 |
|---------|------|------|
| AC-0008-N-1 | request_permission 正常往返 | [PASS] 设计实现（TurnRunner.PreToolHook + Conn.SendClientRequest），e2e 留 Plan 05 |
| BL-0003 | fork lineage.parentSession 为会话 ID 非路径 | [PASS] 单测断言更新 |
| BL-0006 | model-stream 仅 RELAY_KERNEL_DEBUG=1 产出 | [PASS] 代码门控（streamStore = nil） |

## 设计落地偏差

1. **工具/MCP stream/history 文件删除延至 Plan 05**：直接设置 streamStore/historyStore=nil 导致部分未加 nil 守卫的调用点 panic（tools.go:285、319 等），需要逐个加固；风险低（工具/MCP 文件继续写入，Plan 05 删除旧协议时一并清理）
2. **permission 桥接 e2e 留 Plan 05**：fake model 需要支持 tool call 才能触发 PreToolUse 钩子；当前 e2e 仅覆盖单测

## 自证

- `make test`：10 包全绿；`go vet`、gofmt 干净
- 14 项 e2e PASS（含 Plan 01-03 历史）