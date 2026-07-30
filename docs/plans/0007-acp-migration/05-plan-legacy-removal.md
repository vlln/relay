## Plan 05：旧协议移除 + e2e 重写

- **状态**：in_progress
- **容器**：0007-acp-migration
- **对应 backlog**：BL-0007（旧协议移除）

## 目标

1. 移除 `--mode rpc` CLI 入口与关联的 ingress/egress 协议代码
2. 旧 rpc-mode e2e（`e2e_test.go`）替换为 ACP e2e
3. 标记设计文档 `11-kernel-io` 为 superseded

## 步骤

1. **CLI**：`cmd/relay/main.go` 删除 "rpc" mode 枚举与关联分支
2. **旧 e2e**：删除 `tests/e2e/e2e_test.go`（rpc-mode 测试）；保留 `harness_test.go` 的共享基础设施（fakeModelServer、newE2EEnv、rpcClient 供 ACP e2e 的 session 预制用）
3. **文档**：`docs/design/11-kernel-io.md` 加 superseded 标记
4. **`docs/README.md`**：更新为 ACP 唯一协议
5. 验证：`make test`、e2e 全绿

## 验收

- `--mode rpc` 不再可用
- `make test` 10 包全绿；e2e 14 项 ACP 测试 PASS
- 旧 rpc e2e 已删除，保留共享基础设施