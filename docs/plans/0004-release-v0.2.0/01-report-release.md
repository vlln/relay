---
title: Report 01 — v0.2.0 发布（staging + production + 迭代复盘）
description: 存储模型 v2 迭代发布留档：staging 冒烟结果、production 批准与执行、监控/回滚判定、迭代复盘（工期偏差、问题总结、改进点）。
type: report
status: complete
created: 2026-07-29T05:30:00Z
---

# Report 01: v0.2.0 发布

## 版本

`v0.2.0`（自 v0.1.0-beta 语义化递增：含破坏性变更——session layout version 3，旧版会话拒绝打开无迁移）。变更明细见 [CHANGELOG.md](../../../CHANGELOG.md)。

## staging 冒烟

| 项 | 命令 | 结果 |
|----|------|------|
| 全量测试 | `make test`（10 包含黑盒 e2e） | [PASS] |
| 构建制品 + 核心命令冒烟 | `make quickstart`（构建 + 临时 HOME + 假模型 print 回合） | [PASS] 输出 "You said: hello relay" |
| 容器镜像构建 + 冒烟 | `make verify-container-build` | [PASS] relay:local 构建成功，缺 profile 报错冒烟符合预期 |

## production 发布

- 批准：人类显式批准（对话确认"同意"，2026-07-29）
- 发布策略：一次性发布（单二进制制品 + 容器镜像，无流量灰度概念）
- 合并 `release/v0.2.0` → `main`（a1fd0da）+ `develop`（310116b）；tag `v0.2.0` 打于 main；release 分支已删
- push：main、develop、v0.2.0 已推送 origin（触发 CI main/develop + Release Binaries + Release Image 四个工作流）
- 生产冒烟：**失败 → 回滚**（CI release 工作流四类失败，详见 [0005-hotfix-release-cd](../0005-hotfix-release-cd/README.md) 失败分类表）。v0.2.0 tag 已删除，无制品泄漏（Release Binaries 全腿失败于构建期、ghcr 从未推送、GitHub Release 未创建）。
- 制品分发：**v0.2.0 无制品**；修复后由 v0.2.1 重新发布（见下节）。

## 监控判定与回滚

- 核心指标 + 阈值 + 观察窗口：发布型 CLI 无运行时服务指标；实例化为「制品安装后冒烟」——tag 推送后 CI release 工作流构建成功 + 制品下载执行 `relay --agent base --mode print` 回合通过，观察窗口 = CI 工作流运行期（约 10 分钟）。
- 回滚方案：删除 tag + 撤回 GitHub Release 制品（`git tag -d` + 远端删 tag + gh release delete），main 历史不回滚（release 合并为快进式追加，缺陷走 hotfix）。
- 判定结论：**v0.2.0 判定失败，执行回滚**（tag 删除 + 无 Release 可撤）；**v0.2.1 判定通过**——四个工作流（CI main、CI develop、Release Binaries、Release Image）结论全部 success，Release Image 含镜像构建、trivy 扫描、cosign 签名与验签、冒烟全部通过，观察窗口内无异常。

## v0.2.1 hotfix 再发布（production 实际生效版本）

- 修复与验证见 [0005-hotfix-release-cd](../0005-hotfix-release-cd/README.md)；合并 `hotfix/v0.2.1` → `main`（af4e210）+ `develop`（96fd705），tag `v0.2.1` 打于 af4e210，均已 push。
- 制品分发核对：
  - GitHub Release `v0.2.1`：4 平台 tar.gz + sha256（darwin-amd64/darwin-arm64/linux-amd64/linux-arm64）共 8 个资产，`gh release view` 核对一致。
  - ghcr.io/vlln/relay-go：`0.2.1`、`0.2`、`sha-af4e210`、`latest` 四标签已推送（release-image 工作流日志核对；附 provenance/SBOM attestation + cosign 签名）。

## 迭代复盘

- **工期**：DESIGN（ADR-0002 + AC-0002）→ TEST_INFRA 增量检查 → DEVELOP 4 Plan → SYSTEM_TEST（黑盒 e2e + 沙箱）→ RELEASE，单迭代串行 2 天（2026-07-28 ~ 07-29），无显著偏差。
- **问题总结**：
  1. DEVELOP 验收审查发现 Report 证据链失真一处（AC-0002-F-1 误引测试），补录真实用例后闭环——验收审查环节证明了自身价值。
  2. SYSTEM_TEST 沙箱发现 e2e 基建隐式依赖宿主机 `~/.relay`（hermeticity 破口），同阶段修复。
  3. agents/base 携带悬空 skill 引用（pre-existing），SYSTEM_TEST 内直接移除。
  4. Spec 现状翻转时产生文档残段，精确文本 Edit 修复——大文档改写应优先小块 Edit 而非脚本切块。
- **改进点**：BL-0002（tree ingress 无 ready 帧）、BL-0003（fork lineage parentSession 语义）已录 backlog 候选下轮迭代。
- **发布管线首跑失败教训（v0.2.0 → v0.2.1 hotfix）**：release 工作流自引入以来从未实战运行，TEST_INFRA 清理只覆盖 ci.yml，release-binaries/release-image 残留 provider-gateway 配置；发布矩阵声明了从未可建的 windows-amd64；Dockerfile/go.mod Go 版本落后携带 stdlib CVE 直至 trivy 拦下。教训：① CD 工作流必须至少 dry-run 验证一次（已加 cross-compile 门禁，release 工作流本身仍缺 tag 前演练手段——下轮 DESIGN 可考虑 workflow_dispatch 演练）；② 平台支持矩阵必须与代码实际可编译目标对齐，矩阵变更须过编译门禁；③ 基座与工具链版本升级应纳入例行维护而非等扫描器拦截。
