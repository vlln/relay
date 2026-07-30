## Plan 02：session/prompt turn 桥接 + session/cancel + session/set_config_option

- **状态**：in_progress
- **容器**：0007-acp-migration
- **对应 backlog**：BL-0007（turn 生命周期三方法）

## 目标

ACP 三方法接入内核 turn 执行：`session/prompt`（事件流桥接 + stopReason 收尾）、`session/cancel`（abort + cancelled）、`session/set_config_option`（落 record + 广播 + 全量响应）。

## 契约依据

- interface-0001 §6（prompt：内容块子集、事件序列、stopReason 五值、-32003 busy）、§7（cancel 语义）、§8（config option 两 select、落盘规则、全量响应）
- AC-0003 的 AC-0004（turn 事件流）、AC-0005（cancel）、AC-0006（set_config_option）

## 架构决策

1. **复用 RunIngressEventLoop**：acp 模式的 turn 执行走与 rpc 模式相同的内核循环（busy 检测、abort 通道、result/error 帧按 request id 关联），不重写 turn 编排。桥接层 = 翻译 egress sink + IngressResult 推送
2. **消息 chunk 缓冲策略**：assistant 消息以落盘 record 为源发出（messageId = record id，与 load 重放严格一致，复用 replayMessage 同构映射）；stream_event delta 不转发。单 chunk 承载整消息是 §6.2/B-1 合法形状。真·增量流式（delta 即出）需要内核 record id 预分配支持，留后续增量（Report 记为已知偏差）
3. **tool_call 状态机**：assistant entry 的 tool_use → pending + in_progress（内核无单独执行开始事件，合成）；tool_result entry → 终态；turn 结束时仍 open 的调用 → failed（cancel 场景 AC-0005-F-1）
4. **usage_update**：assistant entry 携带 usage 时发出，used=input tokens（投影口径），size=上下文窗口
5. **set_config_option**：server 侧校验 configId/value 在已宣告 options 内（-32602）；driver 调 EventLog.AppendModelChange/AppendModelOptionsChange 落 record；projector 的 RuntimeState 折叠保证下次模型请求生效；广播 config_option_update 后回全量配置状态
6. **cancel**：driver 经 input channel 推 IngressTypeAbort（FIFO 保证先于其后的新 prompt）；空闲 no-op；aborted result → stopReason=cancelled（即使底层报错）

## 步骤

1. `internal/acp/turn.go`：TurnDriver 接口 + SessionState.Turn 字段 + 三方法 handler（含 -32002/-32602/-32003 校验）
2. `cmd/relay/acp_turn.go`：acpTurnDriver（input channel、翻译 sink、pending prompt 关联、open tool call 追踪）
3. cmd/relay/acp.go：引擎就绪后启动事件循环 + 接线 conn
4. 单测：busy/-32002/块变体 -32602/cancel 空闲 no-op/set_config 校验与落盘
5. e2e：fake 模型 prompt 全流程（AC-0004-N-1/N-2、B-1）、慢模型 cancel（AC-0005-N-1/E-1/F-1）、set_config（AC-0006 四场景）、模型故障（AC-0004-F-1）

## 验收

- AC-0004/0005/0006 全部场景 [PASS]
- `make test`、`go vet`、gofmt 干净
