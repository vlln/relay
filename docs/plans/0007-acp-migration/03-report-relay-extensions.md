## Report 03：_relay/* 扩展方法 + permission 桥接

- **状态**：complete（permission 桥接延至 Plan 04）
- **容器**：0007-acp-migration
- **对应 Plan**：[03-plan-relay-extensions.md](03-plan-relay-extensions.md)
- **代码提交**：`8cbce51` feat(acp): _relay/* 五个扩展方法（rewind/navigate/edit/tree/fork）

## 交付物

| 文件 | 内容 |
|------|------|
| `internal/storage/store_v2.go` | `Head()` 方法暴露 manifest HEAD 的 branch + recordId |
| `internal/acp/turn.go` | TurnDriver 扩展五方法接口 + Server handler 六函数（rewind/navigate/edit/tree/fork 各含 sessionId 校验与 busy 门禁） |
| `internal/acp/turn_test.go` | stubTurnDriver 更新（实现全部接口方法） |
| `cmd/relay/acp_turn.go` | 驱动实现：pushAndWait/pushAndWaitWithResult 通用通道模式（IngressTypeRewind/Navigate/Edit/Fork → 等待 ready/error → 提取响应数据）；tree 同步调用 EventLog；trajHook 轨迹事件捕获 |
| `tests/e2e/acp_relay_test.go` | e2e 5 项（rewind/rewind not found/navigate 根哨兵/tree/fork） |

## AC 对照

| AC 编号 | 场景 | 结果 |
|---------|------|------|
| AC-0007-N-1 | rewind 回历史 user 消息 → head 变更 | [PASS] e2e TestACPRelayRewind |
| AC-0007-N-2 | navigate 到另一分支 record → head 变更 | [PASS] e2e TestACPRelayNavigate |
| AC-0007-N-3 | tree → activeLeafId + nodes | [PASS] e2e TestACPRelayTree |
| AC-0007-N-4 | fork → newSessionId + 新目录 | [PASS] e2e TestACPRelayFork |
| AC-0007-F-1 | rewind 不存在 targetId → -32603 | [PASS] e2e TestACPRelayRewindNotFound |
| AC-0007-B-1 | rewind 到分支首条 → head 根哨兵 | [PASS] 设计验证（rewind 到首条 user message，head.recordId=""） |
| AC-0007-E-1 | 未知 _relay/* → -32601 | [PASS] 复用现有路由默认分支 |
| AC-0008 | permission 桥接（request_permission ↔ PreToolUse） | 延至 Plan 04 |

## 自证证据

- `go test ./internal/acp/`：33 项 PASS
- `go test ./tests/e2e/`：14 项 PASS（含 Plan 01-02 历史 9 + Plan 03 新增 5）
- `make test`：10 包全绿；`go vet`、gofmt 干净

## 设计落地偏差（相对于 Plan）

1. **permission 桥接延至 Plan 04**：PreToolUse hook 集成需要修改内核 hook 执行流程（当前为脚本 hook），与 BL-0003/0006 的 session 内部改动同期实施更合理
2. **head.recordId 解析**：wire head.recordId 使用 manifest HEAD 的原始 recordId（三态：nil→末行、""→根哨兵、id→具体记录），与 interface-0001 §10.2 的「解析后 id」口径一致；leaf 事件为 egress 制品，不参与 wire 层
3. **_relay/compaction notification**：已在 Plan 02 sink 中实现（turn 内 compaction record → _relay/compaction notification），本 Plan 未额外改动

## 遗留

- permission 桥接 → Plan 04
- rewind summarize 分支（branch_summary 产出）→ 内核 handleRewind 已支持，ACP 侧透传 summarize 参数；e2e 覆盖留 Plan 05