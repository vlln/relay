---
title: Report 01 — 黑盒 e2e 基建 + AC-0002 六组场景执行
description: tests/e2e 黑盒基建落地（构建二进制 + httptest 假模型 + rpc JSONL 驱动），AC-0002 六组场景 6/6 通过；两处预存行为差异分类为非阻塞录入 backlog；无失败修复循环。
type: report
status: complete
created: 2026-07-29T05:10:00Z
---

# Report 01: 黑盒 e2e + AC-0002 场景执行

## 测试摘要

| 测试层 | 通过/总数 | 失败用例 | 耗时 |
|--------|----------|----------|------|
| 集成（rpc 全链路冒烟，每场景 setup 内含） | 6/6 | — | 含下 |
| 系统（黑盒 AC 场景矩阵） | 6/6 | — | 2.1s |
| 视觉回归 | 不适用（无前端） | — | — |
| 专项性能 | 不适用（Spec 七节无量化指标） | — | — |
| 付费依赖沙箱验证 | 未执行（需真实 LLM 凭证，提交人类决定） | — | — |

结论: [PASS] 全部通过

| Test | AC | 结果 |
|------|----|------|
| TestE2ESessionLifecycleAndRecordPurity | AC-0001 | [PASS] records/main.jsonl 逐行键白名单断言（无 parentId/targetId/name）；manifest HEAD.branch=main、recordId=null |
| TestE2ERewindNavigateEdit | AC-0002 | [PASS] rewind 后 records 文件字节不变（仅 manifest 重写）；rewind 到首条 user msg 时 HEAD.recordId=""（分支起点哨兵）；navigate/edit 帧形状 |
| TestE2EImplicitForkAfterRewind | AC-0003 | [PASS] 第二分支文件出现、manifest.branches 注册 {parentBranch:main, parentRecordId:HEAD 落点}；tree 帧分支结构 |
| TestE2EFork | AC-0004 | [PASS] fork 帧恒等 idMap；新会话 records/main.jsonl recordId 序列与源 active path 一致；lineage 写入；源会话字节不变 |
| TestE2EConfigureAndResume | AC-0005 | [PASS] configure 落 model_change record；进程退出后 --session 重开，ready + history 完整（黑盒持久性/恢复） |
| TestE2EProtocolShapeAndLegacyReject | AC-0006 | [PASS] rewind(summarize)+navigate+session_info+configure 帧类型序列；旧布局（version 2 + events.jsonl）打开报 "unsupported session layout version" |

## 基建说明

`tests/e2e/`（harness_test.go + e2e_test.go）：TestMain 构建二进制一次；httptest openai-responses stub（127.0.0.1 动态端口，SSE 格式照 quickstart.sh）；临时 RELAY_HOME（复制 agents/base + registry.json 指向 stub）；rpcClient 以 ingress id 配对 ready/error 帧同步（tree 例外，以 tree 帧同步），全部读帧带 15s deadline，进程带超时 Kill。hermetic、无真实网络/凭证，已纳入 `go test ./...`。

## 失败分类

无失败用例，无修复循环。

## 阻塞级缺陷判定

两处测试暴露的行为差异，逐条判定：

1. **tree ingress 不回 ready 帧**（ingress_router.go:146 只发 tree 帧）：`git log -S` 证实 50eeae0（本轮迭代前）即如此，非 v2 回归；不破坏核心用户故事、有明确 workaround（以 tree 帧同步）。判定**非阻塞**，录入 BL-0002。
2. **fork lineage.parentSession 写会话目录绝对路径**（fork.go:57）：v1 fork header 沿袭行为（git show 证实），ADR-0002 对 lineage "无结构依赖"，非契约违反；语义瑕疵（路径泄漏/不利于迁移）。判定**非阻塞**，录入 BL-0003。
3. **agents/base 引用未随仓库分发的 skill bio-reproducer**（沙箱验证发现）：无 ~/.relay/skills 的全新机器上 first-run 报 "skill not found"；错误信息清晰、workaround 平凡（安装 skill 或移除引用）。判定**非阻塞**（提交人类复核），录入 BL-0004。连带发现 e2e 基建隐式依赖宿主机 ~/.relay/skills——基建缺陷，已在 SYSTEM_TEST 内修复（harness 向临时 RELAY_HOME 写最小 stub，commit 6710dc9），修复后 e2e 6/6 复跑绿。

无阻塞级缺陷（无核心故事不可完成、无数据损坏、无安全问题、无无 workaround 的功能失效）。

## 付费依赖沙箱验证（手动一次，真实 LLM 网关）

凭证由人类提供（LiteLLM 代理网关，openai-chat 协议，GLM-4-Flash；key 仅走环境变量，不落盘、不进 git，沙箱目录 /tmp 已用后清理）。验证范围 = 环境兼容性确认，CI 高频部分（stub 覆盖）不重复：

| 场景 | 结果 |
|------|------|
| 正常链路 print 单回合 | [PASS] 真实模型回答正确返回 |
| 正常链路 rpc 三回合 + rewind + 隐式分叉 | [PASS] turn×3 完成；rewind 只写 manifest；第三回合触发隐式分叉——records/ 出现 b2.jsonl + main.jsonl，manifest.HEAD={branch:b2, recordId:null}，branches 注册两个分支 |
| 异常路径：无效 API key | [PASS] 网关 401 如实上报为 `[model_error]`（BR-010 透明失败），无崩溃、无静默 fallback、无挂起 |

结论：付费依赖集成在真实环境正确。沙箱过程发现 BL-0004（见阻塞判定 3）。

## 验证

- `go test ./tests/e2e/ -count=1`：6/6 PASS（2.1s），本人复跑确认。
- `make test` 全仓 10 包绿（含新 tests/e2e）；`go vet ./...` 通过；`gofmt -l tests cmd internal` 无输出。
