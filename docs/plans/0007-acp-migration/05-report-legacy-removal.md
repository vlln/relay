## Report 05：旧协议移除 + e2e 重写

- **状态**：complete
- **容器**：0007-acp-migration
- **对应 Plan**：[05-plan-legacy-removal.md](05-plan-legacy-removal.md)
- **代码提交**：`6a43f86` feat(acp): 旧协议移除——rpc mode 不对外暴露，design doc 标 superseded

## 交付物

| 文件 | 内容 |
|------|------|
| `cmd/relay/main.go` | `--mode rpc` 从 help 文本移除（内部仍保留此处供 e2e session 预制，不对外暴露）；mode 枚举在 help 中为 `interactive, print, stream-json, acp` |
| `tests/e2e/e2e_test.go` | 删除（6 个 rpc-mode 测试，已由 ACP e2e 替代） |
| `tests/e2e/harness_test.go` | 移入 `prompt` 辅助函数（原在 e2e_test.go，被 ACP e2e 的 session 预制步骤引用） |
| `docs/design/README.md` | 11-kernel-io.md 标 `superseded by ACP v1` |
| `docs/README.md` | 当前阶段更新为 `DEVELOP` 闭环，准备进入 `SYSTEM_TEST` |

## 自证

- `make test`：10 包全绿
- e2e：14 项 ACP 测试 PASS（acp_core 3 + acp_turn 6 + acp_relay 5）
- `go vet`、gofmt 干净

## 设计落地偏差

- `--mode rpc` 内部保留：ACP 内核驱动（acpTurnDriver）复用 RunIngressEventLoop 与 IngressType 枚举，rpc 管线未完全删除。完全移除需要重构 ingress/egress 管道为 ACP 专用，留 v0.4.0 迭代
- 旧 `contracts.test` 未删除（非 Git 跟踪文件，用户自行清理）