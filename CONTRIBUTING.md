## 一、开发环境

需要 Go toolchain（版本以 [go.mod](go.mod) 声明为准，当前 1.26.1）。无外部服务依赖。

```bash
make build   # 构建 ./relay（go build -o relay ./cmd/relay）
make test    # 全量测试（go test ./...）
```

**构建/配置入口：**

| 文件 | 用途 |
|------|------|
| [go.mod](go.mod) | 依赖声明 |
| [Makefile](Makefile) | 构建/测试入口 |
| [Dockerfile](Dockerfile) | 容器镜像构建 |

---

## 二、代码风格

- 格式化：gofmt（提交前必须无 diff）；`make vet` 通过
- 命名：
  - 文件：snake_case（Go 惯例）
  - 变量/函数：camelCase（导出标识符 PascalCase）
  - 类型/接口：PascalCase
  - 常量：camelCase / PascalCase（Go 惯例，不用 UPPER_SNAKE_CASE）

---

## 三、Commit 规则

### 格式

```
<type>(<scope>): <简短描述>
```

| type | 说明 |
|------|------|
| feat | 新功能 |
| fix | Bug 修复 |
| docs | 文档变更（必须独立提交，不与代码混合） |
| refactor | 重构 |
| test | 测试相关 |
| chore | 构建/工具/依赖 |

### devloop 约定

- 文档变更和代码变更永远分开 commit
- 阶段推进伴随独立 commit，前缀 `docs(state):`
- 文档 commit 格式：`docs(<scope>): <简述>`

---

## 四、分支策略

遵循 Gitflow：

```
main     ─────●──────────●────→  (tag: v0.1.0, v0.2.0)
              ↑          ↑
release  ──── v0.1.0 ─── v0.2.0
              ↑          ↑
develop  ────●──●──●──●──●──→  (持续集成)
              ↑  ↑  ↑
             ci/ feat/ fix/
```

| 分支 | 用途 | 从哪拉 | 合并到哪 |
|------|------|--------|---------|
| `main` | 仅含 release 节点，始终可部署 | — | — |
| `develop` | 持续集成分支 | `main` | — |
| `feat/*` `refactor/*` `perf/*` | 功能开发 | `develop` | `develop` |
| `ci/*` `test/*` `build/*` | 基建搭建 | `develop` | `develop` |
| `fix/*` | 集成修复 | `develop` | `develop` |
| `spike/*` | ADR 技术验证 | `develop` | 不合并（保留） |
| `release/*` | 版本发布 | `develop` | `main` + `develop` |
| `hotfix/*` | 生产热修复 | `main` | `main` + `develop` |

一个执行容器 = 一个分支，编号与执行容器对应。分支类型与 commit type 一致。

Merge 策略：feature 分支合并到 develop 使用 merge commit（保留 TDD 证据链）；禁止 force-push 已推送分支。

---

## 五、版本策略

版本格式遵循 `MAJOR.MINOR.PATCH`（X.Y.Z），参考 [Semantic Versioning](https://semver.org/)：

| 段 | 何时升 | 示例 |
|----|--------|------|
| MAJOR | 不兼容的 API 变更 | `0.1.0 → 1.0.0` |
| MINOR | 新增功能，向后兼容 | `0.1.0 → 0.2.0` |
| PATCH | 向后兼容的 bug 修复 | `0.1.0 → 0.1.1` |

MAJOR=0 期间（0.x.y）：MINOR 升功能，PATCH 修 bug。契约驱动下 API 实际稳定，版本号仅反映语义。

devloop 特有约定：
- 首次发布从 `0.1.0` 起步
- RELEASE 阶段在 `main` 上打 tag，格式 `vX.Y.Z`
- hotfix 升 PATCH：`v0.1.0 → v0.1.1`

---

## 六、测试

### 测试命令

| 命令 | 用途 |
|------|------|
| `make test`（`go test ./...`） | 单元测试 + 包内集成测试 |
| `make vet`（`go vet ./...`） | 静态检查 |

MR 门禁：本地合并到 `develop` 前 `make test` + `make vet` 全绿 + `gofmt -l cmd internal` 无输出；CI（GitHub Actions，push 到 main/develop 与 PR 触发）执行同一组检查 + 构建 + 容器镜像验证。

系统测试（CLI 端到端）：当前无独立框架。BL-0001（存储 v2）为内核内部重构，egress 协议与 CLI 面不变，验收在包内测试层闭环；待 CLI 行为面变更的迭代再引入进程级 e2e 框架并更新本节。

### 测试目录

| 层级 | 目录路径 | 说明 |
|------|---------|------|
| 单元测试 | 各包内 `*_test.go`（colocated） | 与源码同包 |
| 集成测试 | 各包内 `*_test.go`（colocated） | 包内多组件协作，同目录 |

---

## 七、PR 流程

本项目当前为维护者单人开发：不经过 GitHub PR，功能分支本地合并到 `develop`，合并前必须通过 MR 门禁（`make test` + `make vet` 全绿）。PR 模板与 Review 要求在引入协作者时补充。

---

## 八、行为准则

参考 [Contributor Covenant](https://www.contributor-covenant.org/) v2.1。

---

## 九、许可证

待定（仓库当前未声明 LICENSE，首次 RELEASE 前确定）。
