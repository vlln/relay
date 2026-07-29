---
title: Report 01 — TEST_INFRA 增量检查结论（BL-0001）
description: 增量检查四项结论 + 依据 + 证据路径：两处 CI/格式漂移已修复，无新增基建需求，可进入 DEVELOP。
type: report
status: complete
created: 2026-07-28T12:45:00Z
---

# Report 01: TEST_INFRA 增量检查结论

本轮 DESIGN 增量：BL-0001 存储模型 v2（[ADR-0002](../../adr/0002-storage-multibranch.md)，accepted）。内核内部模块替换，egress 协议与 CLI 面不变。

## 增量检查表

| 检查项 | 结论 | 依据 |
|--------|------|------|
| 既有测试基建 ADR 覆盖本轮需求 | 通过，无需新增 | 本轮无新测试层需求：存储重构由 colocated 单测 + 包内集成测试覆盖；零第三方依赖策略不变（ADR-0001），无新 Mock/付费依赖。既成基建决策已补录于 ADR-0001，本轮无新基建决策，故不新增测试基建 ADR |
| 测试框架/Mock 支持新增模块 | 通过 | `go test ./...` colocated 覆盖施工面（internal/storage、internal/contracts、internal/session）。唯一外部依赖 LLM provider 由 `httptest.NewServer` 本地替身覆盖正常/异常/超时（internal/llm/client_test.go、internal/session/tools_test.go），付费调用不进流水线 |
| 架构规则文件与契约一致 `[适用]` | N/A | 单 go.mod、单进程 monolith，非多模块/多服务项目 |
| CI/门禁仍正常 | 发现 2 处漂移，已修复 | 见下「缺口修复」 |

## 缺口修复

1. **CI 残留已删除模块的 job**：`50eeae0` 删除 provider-gateway 后，`.github/workflows/ci.yml` 仍含 provider-gateway job（`go-version-file: provider-gateway/go.mod` 必然失败），containers job 的 `needs` 也引用它。已移除 job 并修正 `needs: [relay]`。
2. **gofmt 门禁缺失 + 格式漂移**：CONTRIBUTING 要求提交前 gofmt 无 diff，但 CI 不检查，仓库实有 12 个文件漂移。已 `gofmt -w` 对齐，并在 CI relay job 增加 `gofmt check` 步骤（`test -z "$(gofmt -l cmd internal)"`）。
3. **CI 触发面**：push 触发仅 main，与 develop 持续集成分支定位不符，补 `develop`。

附带修正（文档漂移，独立 docs commit）：

- `docs/adr/README.md` 索引状态 proposed → accepted，与 ADR-0001/0002 frontmatter 对齐。
- `CONTRIBUTING.md` §六 测试段占位填写：MR 门禁定义、测试目录表、系统测试（CLI e2e）暂缓决策——本轮 egress/CLI 面不变，验收在包内测试闭环；待 CLI 行为面变更的迭代再引入。

## 验证证据

- 基线与修复后 `make test` 全绿（9 包 ok）、`make vet` 通过、`gofmt -l cmd internal` 无输出；ci.yml YAML 解析通过。
- 修复提交：`e026dc5 chore(ci): 移除 provider-gateway 残留 job，push 触发补 develop，新增 gofmt 门禁；gofmt 对齐全仓`。
- GitHub 侧流水线未实际触发（本地合并流程，MR 门禁为本地执行，见 CONTRIBUTING §七）；下次 push 到 develop/main 时由 CI 复核。

## 既有基建确认（本轮不改动）

- 质量门禁（过程层）：`go vet` + `gofmt`，工具默认值即阈值，保守起步，不引入额外复杂度/重复代码工具。
- 部署底座（发布型）：`Dockerfile` + `scripts/verify-container-build.sh` + `scripts/verify-image-signature.sh` + CI containers job，满足「打包 + dry-run 验证」实例化；publish/tag 流水线属 RELEASE 阶段。
- 覆盖率：`go test` 原生 `-cover` 可用，未设门槛（本轮无需求）。

## 结论

检查全过，增量缺口已修复，无新增基建搭建需求。**可进入 DEVELOP**（执行容器 0002-storage-v2）。
