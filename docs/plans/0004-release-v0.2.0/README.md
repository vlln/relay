## 执行容器：0004-release-v0.2.0

RELEASE 阶段，存储模型 v2 迭代发布。分支：`release/v0.2.0`（从 develop 拉出，合并回 main + develop）。

## 子任务状态表

| 编号 | 任务 | Plan | Report | 状态 |
|------|------|------|--------|------|
| 01 | staging 冒烟 + production 发布 + 迭代复盘归档 | —（阶段流程直执行） | [01-report](01-report-release.md) | pending |

## 形态档案实例化（发布型 CLI）

- staging = 构建制品 + dry-run 验证：`make quickstart`（构建二进制 + 临时 RELAY_HOME + 假模型完成一个会话回合）、`make verify-container-build`（Docker 镜像构建 + 缺 profile 报错冒烟）。
- production = 正式发布：合并 main + 打 tag `v0.2.0` + GitHub 制品分发（走既有 CI release 工作流）。
- 冒烟 = 安装制品后运行核心命令：quickstart 的 print 回合即核心命令冒烟。
