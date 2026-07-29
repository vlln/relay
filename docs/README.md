## 当前系统状态

| 字段 | 值 |
|------|-----|
| **当前阶段** | `DESIGN` |
| **设计评估** | v0.2.1 发布闭环（BL-0001 存储 v2 交付：v0.2.0 管线首跑失败回滚 → hotfix v0.2.1 四工作流全绿、制品核对一致）。进入 DESIGN 新一轮迭代，候选 BL-0002/0003/0005 |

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
