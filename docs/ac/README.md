## 写作要求

- 每条 AC 编号格式：`AC-xxx-N/B/E/F-n`（N=正常，B=边界，E=异常，F=失败）
- 前置条件必须可复现（如"会话目录下存在 events.jsonl 且含 3 条 message"）
- 操作步骤必须可执行（如"向 kernel 发送 rewind ingress，targetId=xxx"）
- 预期结果必须可验证（如"activeLeafID 变为 xxx，投影只含前 2 条消息"）
- 只写正常流程的 AC 属于无效 AC

## 状态说明

| 状态 | 含义 |
|------|------|
| draft | 编写中 |
| proposed | 编写完成，待门禁审查 |
| active | 审查通过，当前生效 |

## 文档列表

| 编号 | 标题 | 状态 | 覆盖模块 |
|------|------|------|---------|
| [0001](0001-session-kernel.md) | 会话内核验收标准（v1 events.jsonl 模型，已被 0002 取代） | superseded | session / storage |
| [0002](0002-session-storage-v2.md) | 存储模型 v2 验收标准（ADR-0002） | active | storage / session |
| [0003](0003-acp-diagnostics.md) | ACP 协议与诊断政策验收标准（ADR-0003 / ADR-0004） | proposed | acp / session / storage |
