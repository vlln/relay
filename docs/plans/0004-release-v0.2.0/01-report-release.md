---
title: Report 01 — v0.2.0 发布（staging + production + 迭代复盘）
description: 存储模型 v2 迭代发布留档：staging 冒烟结果、production 批准与执行、监控/回滚判定、迭代复盘（工期偏差、问题总结、改进点）。
type: report
status: draft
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
- 生产冒烟：待回填（CI 工作流结论）
- 制品分发：待回填（Release Binaries / Release Image 工作流）

## 监控判定与回滚

- 核心指标 + 阈值 + 观察窗口：发布型 CLI 无运行时服务指标；实例化为「制品安装后冒烟」——tag 推送后 CI release 工作流构建成功 + 制品下载执行 `relay --agent base --mode print` 回合通过，观察窗口 = CI 工作流运行期（约 10 分钟）。
- 回滚方案：删除 tag + 撤回 GitHub Release 制品（`git tag -d` + 远端删 tag + gh release delete），main 历史不回滚（release 合并为快进式追加，缺陷走 hotfix）。
- 判定结论：待回填。

## 迭代复盘

- **工期**：DESIGN（ADR-0002 + AC-0002）→ TEST_INFRA 增量检查 → DEVELOP 4 Plan → SYSTEM_TEST（黑盒 e2e + 沙箱）→ RELEASE，单迭代串行 2 天（2026-07-28 ~ 07-29），无显著偏差。
- **问题总结**：
  1. DEVELOP 验收审查发现 Report 证据链失真一处（AC-0002-F-1 误引测试），补录真实用例后闭环——验收审查环节证明了自身价值。
  2. SYSTEM_TEST 沙箱发现 e2e 基建隐式依赖宿主机 `~/.relay`（hermeticity 破口），同阶段修复。
  3. agents/base 携带悬空 skill 引用（pre-existing），SYSTEM_TEST 内直接移除。
  4. Spec 现状翻转时产生文档残段，精确文本 Edit 修复——大文档改写应优先小块 Edit 而非脚本切块。
- **改进点**：BL-0002（tree ingress 无 ready 帧）、BL-0003（fork lineage parentSession 语义）已录 backlog 候选下轮迭代。
