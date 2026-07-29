## 当前系统状态

| 字段 | 值 |
|------|-----|
| **当前阶段** | `SYSTEM_TEST` |
| **设计评估** | DEVELOP 闭环（容器 0002-storage-v2：BL-0001 存储 v2 实施完成并合并 develop，24 条 AC 验收通过，验收审查补录 AC-0002-F-1 用例）。进入 SYSTEM_TEST：提测门禁对照 AC-0002 六个 AC 组 |

<!-- Agent 中断恢复时，用 git log --oneline --grep="docs(state):\|docs(plan):" 重建上下文。 -->

## 子目录

| 路径 | 用途 |
|------|------|
| [vision.md](vision.md) | 全局顶层愿景 |
| [spec/](spec/) | Spec 需求规格（用户故事、模块划分、数据模型、非功能指标、术语表） |
| [interface/](interface/) | 接口定义（入参/出参/错误码，适用有 API 时） |
| [adr/](adr/) | 架构决策记录 |
| [plans/](plans/) | 任务执行容器 |
| [ac/](ac/) | 验收标准 |
| [backlog.md](backlog.md) | 工程需求池（DESIGN 迭代候选的唯一来源） |
| [design/](design/) | 接入前的设计文档（保留，被 Spec/ADR 引用） |
| [plan/](plan/) | 接入前的计划文档（保留留档） |
