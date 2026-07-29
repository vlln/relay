## 接口定义列表

| 编号 | 标题 | 状态 |
|------|------|------|
| [0001](0001-acp.md) | relay 对外协议（ACP v1）接口定义 | proposed |

## 状态说明

| 状态 | 含义 |
|------|------|
| draft | 编写中 |
| proposed | 编写完成，待门禁审查 |
| active | 审查通过，当前生效 |

## 说明

relay 的对外线协议已迁移为 ACP v1 + `_relay/*` 扩展（[ADR-0003](../adr/0003-acp-protocol.md)），字段级入参/出参/错误码的权威定义为 [0001-acp.md](0001-acp.md)（首份接口定义文档）。旧自定义 ingress/egress 帧协议（[docs/design/11-kernel-io.md](../design/11-kernel-io.md)）已 superseded；[docs/design/10-ipc.md](../design/10-ipc.md) 的部件 JSONL 成帧底座仍现行，属于内核内部 IPC，不在本目录覆盖范围。
