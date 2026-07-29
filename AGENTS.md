## 一、项目简介

relay 是一个单进程 agent runtime kernel（Go）：以 profile 驱动的会话沙箱执行 agent 循环，通过 ingress/egress 事件协议对外提供会话、rewind/fork、compaction、工具与 hook 编排能力。持久化采用 JSONL 文件，无外部服务依赖。详见 [docs/vision.md](docs/vision.md) 与 [docs/design/](docs/design/)。

---

## 二、项目形态档案

| 项 | 值 |
|----|----|
| 项目形态 | 发布型（CLI 工具，交付单二进制制品） |
| 部署类门禁实例化 | staging = 构建制品 + dry-run 验证；production = 正式发布（打 tag + 分发制品）；冒烟 = 安装制品后运行核心命令（`relay` 启动并完成一个会话回合） |
| 不可委托门禁豁免 | 无 |

---

## 三、文档体系

### 文档类型

| 文档 | 用途 |
|------|------|
| 本文档（AGENTS.md） | 项目入口地图 |
| [CONTRIBUTING.md](CONTRIBUTING.md) | 编码/Commit/文档/测试规范 |
| [CHANGELOG.md](CHANGELOG.md) | 版本变更记录（Keep a Changelog） |
| [docs/vision.md](docs/vision.md) | 全局顶层愿景：业务目标、用户范围、长期理想形态（有 frontmatter） |
| [docs/spec/](docs/spec/) | Spec：需求规格。用户故事、模块划分、数据模型、术语表 |
| [docs/interface/](docs/interface/) | 接口定义：入参/出参/错误码。适用有 API 时 |
| [docs/ac/](docs/ac/) | 验收标准（AC）：正常/边界/异常/失败四场景。测试唯一权威依据 |
| [docs/adr/](docs/adr/) | 架构决策记录：技术选型、方案对比、取舍 |
| [docs/plans/](docs/plans/) | 执行容器：对应一个 Git 分支，内含多个最小执行单元（Plan + Report 成对） |
| [docs/backlog.md](docs/backlog.md) | 工程需求池：DESIGN 迭代候选的唯一来源（无 frontmatter） |
| [docs/design/](docs/design/) | 接入前的设计文档（保留）：详细机制设计的权威参考，被 Spec/ADR 引用 |
| [docs/README.md](docs/README.md) | 子目录索引 + **当前系统状态** |
| 各级 README.md | 该目录的索引和状态说明 |

### 文档目录结构

```
项目根目录
├── AGENTS.md
├── CONTRIBUTING.md
├── CHANGELOG.md
├── docs/
│   ├── README.md          # 索引 + 当前系统状态
│   ├── vision.md
│   ├── backlog.md
│   ├── spec/              # Spec（含 README.md 索引）
│   ├── interface/         # 接口定义（含 README.md 索引）
│   ├── ac/                # 验收标准（含 README.md 索引）
│   ├── adr/               # 架构决策记录（含 README.md 索引）
│   ├── plans/             # 执行容器（含 README.md 索引）
│   ├── design/            # 接入前设计文档（保留）
│   └── plan/              # 接入前计划文档（保留）
├── cmd/relay/             # CLI 入口
├── internal/              # kernel 各包
└── agents/                # agent profile 定义
```
