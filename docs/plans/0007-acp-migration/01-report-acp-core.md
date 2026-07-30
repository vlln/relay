## Report 01：internal/acp 生产包 + `--mode acp` + initialize/session 生命周期

- **状态**：complete
- **容器**：0007-acp-migration
- **对应 Plan**：[01-plan-acp-core.md](01-plan-acp-core.md)
- **代码提交**：`7e5b696` feat(acp): internal/acp 生产包 + --mode acp 接线

## 交付物

| 文件 | 内容 |
|------|------|
| `internal/acp/acp.go` | 包文档 + 错误码位（JSON-RPC 规范码 + -32002/-32003/-32004） |
| `internal/acp/conn.go` | NDJSON 帧层：Message 判别（ID 非指针 RawMessage）、写锁串行化、反向请求 pending 配对（key=string(rawID)）、孤儿 response 回调 |
| `internal/acp/server.go` | 单读循环 + per-request goroutine；initialize 前置门禁（-32600）；batch 数组帧 -32600；非法 JSON -32700 连接不中断 |
| `internal/acp/handlers.go` | initialize（版本协商恒回 1、能力公告含 `_meta.relay` 五扩展）；session/new（§4.3 幂等表、cwd/mcpServers/additionalDirectories 校验、-32004）；session/load（-32002/-32602/-32603、重放完成才回空 result） |
| `internal/acp/replay.go` | 活跃路径投影 → notification 序列（§5.2 全表：消息块拆分、tool_call pending→终态同流、compaction/branch_summary、config_option_update 全量快照追踪、ToolKind 映射表） |
| `cmd/relay/acp.go` + `main.go` | `--mode acp` 接线；acpProvider 桥接 KernelEngine（启动期绑定解析、--fork、Create 落盘 + chdir 对齐 cwd）；version 变量（ldflags 注入位） |

## AC 对照

| AC 编号 | 场景 | 结果 |
|---------|------|------|
| AC-0001-N-1 | initialize 响应形状（protocolVersion=1、loadSession、_meta.relay、authMethods=[]） | [PASS] 单测 TestInitializeResponseShape |
| AC-0001-B-1/B-2 | 版本宣告 0/2 → 恒回 1 不报错 | [PASS] 单测 TestInitializeVersionNegotiation |
| AC-0001-E-1 | initialize 前 session/* → -32600，不动内核 | [PASS] 单测 TestRequestBeforeInitialize |
| AC-0001-E-2 | 未宣告方法 → -32601 | [PASS] 单测 TestUndeclaredMethodNotFound |
| AC-0001-F-1 | 非法 JSON → -32700，连接不中断 | [PASS] 单测 TestParseErrorKeepsConnection |
| AC-0002-N-1 | session/new 落盘 session.json/manifest.json/records/main.jsonl | [PASS] e2e TestACPSessionNewCreatesSessionDir |
| AC-0002-B-1 | 启动绑定时幂等返回绑定 id，第二次 -32004 | [PASS] 单测 TestSessionNewIdempotentWhenBound |
| AC-0002-E-1 | 受理后再次 new → -32004，不建第二会话 | [PASS] 单测 TestSessionNewSecondCallRejected |
| AC-0002-F-1 | cwd 不存在 → -32602，连接可用 | [PASS] 单测 TestSessionNewInvalidCwd |
| AC-0003-N-1 | load 重放活跃路径投影，update 流先于响应 | [PASS] e2e TestACPSessionLoadReplaysActivePath + 单测 TestReplayUpdatesMessageSequence |
| AC-0003-B-1 | 空会话 load 零 update 直接成功 | [PASS] 单测 TestSessionLoadEmptySession |
| AC-0003-E-1 | 错误 id → -32002 | [PASS] 单测 + e2e TestACPSessionLoadUnknownID |
| AC-0003-F-1 | 目录损坏 → -32603，data 携带底层错误，无部分重放 | [PASS] 单测 TestSessionLoadCorruptDir |

补充码位：batch -32600、重复 initialize -32600、additionalDirectories -32602、cwd 与 manifest 不一致 -32602 均有单测覆盖。

## 自证证据

- `go test ./internal/acp/`：21 项 PASS
- `go test ./tests/e2e/ -run TestACPSession`：3 项 PASS（真二进制 stdio 驱动）
- `make test`：10 包全绿；`go vet ./...` 与 gofmt 干净

## 设计落地偏差（相对于 Plan）

1. 行长度上限未引入——interface-0001 §2.1 明确「当前不设单行长度上限」，Plan 文档已修正
2. -32005 empty_session 不存在——interface 主控裁决 fork 空会话合法化，load 空会话零 update 成功；Plan 文档已修正
3. load 错误顺序：目录损坏（-32603）优先于 cwd 校验——manifest 不可读时 cwd 无法核对

## 审查结论

独立 subagent 审查因基础设施超时（provider 2h timeout）未能完成，改由主控自审查（对照 interface-0001 逐条核对）。自审查发现并已修复（commit `921889d`）：

1. **blocker**：`frame.Result any + omitempty` 会把空对象动态值判 empty 吞掉——`session/load` 的 `result {}` 不出现于线上，违反 JSON-RPC 响应形状；测试断言同时存在盲区（缺失 result 键与空 result 不可区分）。修复：Result/Params 改 `json.RawMessage`，测试断言硬化
2. **major**：session/new check-then-act 竞态——并发首调可双双通过 newCalls 检查。修复：绑定决策与 Create 全程持锁
3. **minor**：SendClientRequest marshal 失败泄漏 pending。修复：先 marshal 再注册

修复后 `go test -race` 与全量 `make test` 复跑全绿。

## 遗留与已知缺口

- `session/prompt`、`session/cancel`、`session/set_config_option`、`_relay/*` 当前 -32601，由 Plan 02/03 替换
- session/new 的 `mcpServers` 参数已受理校验但未透传内核（内核 MCP 为 profile 驱动）；client 提供的 MCP 列表接入是独立设计点，待后续迭代裁决
- turn 内 permission 反向请求通道（Conn.SendClientRequest）已就绪，桥接在 Plan 03
