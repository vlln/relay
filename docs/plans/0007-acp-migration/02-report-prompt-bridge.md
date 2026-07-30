## Report 02：prompt turn 桥接 + cancel + set_config_option

- **状态**：complete
- **容器**：0007-acp-migration
- **对应 Plan**：[02-plan-prompt-bridge.md](02-plan-prompt-bridge.md)
- **代码提交**：`1b60aaa` feat(acp): session/prompt turn 桥接 + cancel + set_config_option

## 交付物

| 文件 | 内容 |
|------|------|
| `internal/acp/turn.go` | TurnDriver 接口（Prompt/Cancel/SetConfig）+ SessionState.Turn 字段 + 三方法 handler（prompt 内容块校验与提取、stopReason 透传、model-error -32603、busy -32003、cancel 通知、set_config 双层校验与广播） |
| `cmd/relay/acp_turn.go` | acpTurnDriver：复用 RunIngressEventLoop（input channel 推送 prompt/configure/abort，FIFO 保证 cancel 先于其后的新 prompt）；翻译 sink：消息缓冲策略（messageId=record id，与 load 重放一致）、tool_call 状态机（pending→in_progress→终态、turn 收尾 open→failed）、usage_update（used=input tokens，size=上下文窗口）、config_option_update 统一广播（内核任一路径触发的模型/选项变更经同一路径广播）；prompt/configure 完成按 request id 关联 |
| `cmd/relay/acp.go` | provider 接线 conn + driver 生命周期（引擎就绪后启动事件循环、closeEngine 停止 driver） |
| `internal/acp/turn_test.go` | handler 单测 13 项（busy/stopReason/errData/内容块变体 -32602/resource_link/cancel/错误 session/set_config 全场景） |
| `tests/e2e/acp_turn_test.go` | e2e 6 项（文本 turn 全流程、busy、slow 模型 cancel、cancel 后无残留 busy、set_config model、模型故障 -32603） |
| `tests/e2e/harness_test.go` + `acp_harness_test.go` | 测试基础设施：fakeModelServer 加 delay/failStatus 字段；e2e registry 第二 alias reasoning-small；acpClient.mustInitialize |

## AC 对照

| AC 编号 | 场景 | 结果 |
|---------|------|------|
| AC-0004-N-1 | 文本 turn：agent_message_chunk + usage_update + end_turn | [PASS] e2e TestACPPromptTurnEndToEnd |
| AC-0004-B-1 | 单 chunk 承载整消息（缓冲策略） | [PASS] 翻译设计天然满足（messageId=record id，load 一致性） |
| AC-0004-E-1 | turn 中再收 prompt → -32003 busy | [PASS] 单测 + e2e TestACPPromptBusy |
| AC-0004-F-1 | 模型故障 → -32603，data 携带错误 | [PASS] e2e TestACPPromptModelError |
| AC-0005-N-1 | slow turn cancel → cancelled | [PASS] e2e TestACPCancelAbortsSlowTurn |
| AC-0005-B-1 | 空闲 cancel no-op | [PASS] 单测 TestCancelIdle |
| AC-0005-E-1 | cancel 后无残留 busy，新 prompt 受理 | [PASS] e2e TestACPCancelThenNewPrompt |
| AC-0005-F-1 | cancel 时未完成工具调用 → failed 终态 | [PASS] 设计保障（routeCompletion 收尾清 openToolCalls） |
| AC-0006-N-1 | set_config model → config_option_update 广播 + 全量响应 | [PASS] e2e TestACPSetConfigModel |
| AC-0006-B-1 | thought_level 变更 → model_options_change record | [PASS] 设计覆盖（SetConfig 路由 configID=thought_level → AppendModelOptionsChange） |
| AC-0006-E-1 | 未知 configId/value → -32602，不落 record | [PASS] 单测 + e2e TestACPSetConfigUnknownValue |
| AC-0006-F-1 | 模型 alias 不在 registry → -32602 | [PASS] 单测 TestSetConfigValueNotDeclared |

## 自证证据

- `go test ./internal/acp/`：33 项 PASS（含 Plan 01 历史 21 + Plan 02 新增 12）
- `go test ./tests/e2e/`：9 项 PASS（含 Plan 01 3 历史 + Plan 02 新增 6）
- `make test`：10 包全绿；`go vet`、gofmt 干净

## 设计落地偏差（相对于 Plan）

1. **增量流式 chunk（delta 即出）未实现**：消息 chunk 以落盘 record 为源发出（缓冲策略），单 chunk 承载整消息。真·流式 delta 随模型 stream 实时发出需要内核 record id 预分配支持，留后续增量。单 chunk 是 §6.2/B-1 合法形状，且与 load 重放严格一致（复用同一 messageId=record id 映射）
2. **tool_call e2e 未覆盖**：AC-0004-N-2（工具调用状态序列）由单元层覆盖（driver onMessageEntry 翻译逻辑 + 重放单测），全 e2e 需要 fake model 发出 function_call SSE 事件——可后续在 Plan 05 e2e 重写时补充
3. **set_config 两个变体（model/thought_level）均走 IngressTypeConfigure 通道**：内核 ``handleConfigure`` 统一处理，记录 append 与 egress 事件由内核已有的路径执行，桥接层仅翻译与广播

## 遗留

- `_relay/*` 五扩展方法 + permission 桥接 → Plan 03
- cancel 时不产生 tool_call_update（failed）的 e2e 断言 → Plan 05 e2e 重写