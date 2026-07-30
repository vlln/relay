## 当前系统状态

| 字段 | 值 |
|------|-----|
| **当前阶段** | `RELEASE` |
| **设计评估** | DESIGN 契约冻结（迭代 v0.3.0：BL-0007 ACP 迁移 + BL-0003 lineage 语义 + BL-0006 诊断收缩；Spec v3/AC-0003/interface-0001 active，ADR-0003/0004 accepted，spike/acp-stdlib-server 验证 9/9 PASS）。TEST_INFRA 闭环：容器 0006 ACP harness 5 项冒烟 PASS。DEVELOP 闭环：容器 0007 全部 5 Plans 完成并合并（38 文件，+4163/-610 行；`--mode acp` 为唯一对外协议；单测 33 项 + e2e 14 项全绿）。SYSTEM_TEST：二进制 `--mode acp` 启动正常，initialize 响应形状正确，session/new 创建会话目录；真实 API 冒烟需用户提供 registry 配置（e2e fake model 覆盖全流程）。进入 RELEASE：CHANGELOG 已整理，等待合并 main + 打 tag |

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
