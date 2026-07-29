## Plan 01：internal/acp 生产包 + `--mode acp` + initialize/session 生命周期

- **状态**：in_progress
- **容器**：0007-acp-migration
- **对应 backlog**：BL-0007（部分：协议骨架 + 会话生命周期）

## 目标

交付可独立运行的 ACP v1 server 骨架：`relay --mode acp` 在 stdio 上讲 JSON-RPC 2.0 / NDJSON，支持 `initialize`、`session/new`、`session/load`，其余方法返回 -32601。turn 桥接与 `_relay/*` 在后续 Plan。

## 契约依据

- ADR-0003：ACP v1、1:1 进程模型、手写 stdlib server 技术选型（spike 9/9 PASS）
- interface-0001：字段级权威（本 Plan 覆盖 §initialize、§session/new、§session/load 全部正常/边界/异常码位）
- AC-0003：AC-0003-01（initialize）、AC-0003-02（session/new）、AC-0003-03（session/load）

## 实现要点（spike 经验直接继承）

1. **帧层**（`internal/acp/conn.go`）：单读循环 + per-request goroutine + 写锁串行化；ID 用非指针 `json.RawMessage`（区分 notification 与 `"id":null`）；响应 `omitempty`（notification 绝不带 id 字段）
2. **补齐 spike 刻意未做项**：
   - `-32602` params 校验（缺字段/类型错）
   - batch 数组帧 → `-32600`（interface-0001 §2.4）
   - initialize 之前的 `session/*`/`_relay/*` request → `-32600`（§2.4）
   - 重复 initialize → `-32600`（§3.3）
   - 写失败仅降级（ADR-0004 政策）
   - 注：interface §2.1 明确**当前不设行长度上限**（spike 留后续增量），本 Plan 不引入
3. **错误码位**（interface-0001）：-32004 session_already_bound（session/new 幂等表 §4.3）；session/load：id 不等绑定会话 -32002、cwd 与 manifest 不一致 -32602、目录损坏 -32603（无部分重放）；session/new 与 load 的 additionalDirectories 非空均 -32602
4. **session/new 幂等**（§4.3）：启动期未绑定时第 1 次创建并绑定；已绑定时第 1 次幂等返回绑定 id；第 2 次起 -32004
5. **session/load**（§5.2）：重放活跃路径投影为 `session/update` 流，全部发出后才回空 result `{}`；空会话零 update 直接成功；重放 tool_call 序列 pending 首发、紧接终态 tool_call_update（不停留 in_progress）
6. **session/new 响应**：`sessionId` + `configOptions`（§8.1 完整配置状态：model / thought_level 两个 select）
7. **CLI 接线**：`cmd/relay/main.go` mode 枚举加 `acp`；1:1 进程模型（启动期可经 `--session`/`--resume` 等预绑定，未绑定则等 session/new）

## 步骤

1. `internal/acp/`：从 spike 分支取 `spike_server.go` 为底，改名去 spike 前缀，拆 `conn.go`（帧层）/ `server.go`（方法分发）/ `types.go`（ACP v1 类型，对齐 schema/v1）
2. 实现 initialize/session/new/session/load 分发与错误码
3. `cmd/relay/main.go` 接线 `--mode acp`
4. 单测：帧判别、id 配对、错误码位、行上限、幂等绑定（继承 spike 测试思路扩写）
5. e2e：用容器 0006 的 acp_harness 写 AC-0003-01/02/03 正常+异常场景

## 验收

- `make test` 全绿（含新 e2e），`go vet`、gofmt 干净
- AC-0003-01/02/03 各场景在 Report 标 [PASS]
- 未实现方法稳定返回 -32601（后续 Plan 逐步替换）
