## 执行容器：0003-system-e2e

SYSTEM_TEST 阶段，BL-0001 存储 v2 的系统级验证。依据：[AC-0002](../../ac/0002-session-storage-v2.md)（active）。分支：`test/0003-system-e2e`（从 develop 拉出，系统测试基建合并回 develop）。

## 子任务状态表

| 编号 | 任务 | Plan | Report | 状态 |
|------|------|------|--------|------|
| 01 | 黑盒 e2e 基建 + AC-0002 六组场景执行 + 测试报告 | [01-plan](01-plan-e2e-harness.md) | [01-report](01-report-e2e.md) | done |

## 测试层实例化（CLI 工具）

- 集成测试层：rpc 全链路冒烟（二进制启动 + 假模型服务 + 会话回合），无 Mock 替代被测系统。
- 系统测试层：黑盒驱动构建的 relay 二进制（`--mode rpc`，JSONL ingress/egress），覆盖 AC-0002 六个 AC 组代表场景 + 文件系统断言（records/ 纯净度、manifest、分支文件）。
- 视觉回归：不适用（无前端）。专项性能：不适用（Spec 七节明确无量化指标）。付费依赖沙箱验证：适用但需真实 LLM 凭证，列入确认简报由人类决定。
- 单元/开发集成自测已在 DEVELOP MR 门禁执行，本阶段不重复（测试执行边界）。
