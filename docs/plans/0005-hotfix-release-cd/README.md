## 执行容器：0005-hotfix-release-cd

RELEASE 阶段 hotfix：v0.2.0 发布管线失败的修复。分支：`hotfix/v0.2.1`（从 main 拉出，合并回 main + develop，补丁 tag v0.2.1）。

## 子任务状态表

| 编号 | 任务 | Plan | Report | 状态 |
|------|------|------|--------|------|
| 01 | 发布管线修复（CD 残留 + windows 矩阵 + trivy CVE + CI 门禁） | —（hotfix 快速通道） | 01-report（并入 [0004 Report](../0004-release-v0.2.0/01-report-release.md) 监控判定节） | done（v0.2.1 四工作流全绿，制品核对一致） |

## 失败分类（判定结论 + 依据）

| 失败 | 分类 | 依据 |
|------|------|------|
| release-binaries 全 5 腿 `cd provider-gateway: No such file or directory` | 基建缺陷（CD 配置残留） | e026dc5 只清理了 ci.yml，未触及 release 工作流；TEST_INFRA 0001 增量检查范围遗漏 |
| release-image provider-gateway 腿 `path "provider-gateway" not found` | 基建缺陷（同上） | 同上 |
| windows-amd64 编译 `syscall.Getpgid/Kill undefined`（且 ipc 包 Socketpair/Wait4 同为 Unix-only） | 设计范围错误：矩阵声明了从未支持的平台；代码无回归 | internal/ipc 仅 darwin/linux sysattr 文件，beta 起即如此；gh release view v0.1.0-beta 无任何已发布 release（矩阵从未成功） |
| release-image relay 腿 trivy 扫描 exit 1（CRITICAL/HIGH） | 基建/供应链：Go 1.26.1 stdlib CVE | 本地复现 trivy relay:local：net/http2/net/mail/os.Root/mime 等 CVE，修复版本 1.26.3~1.26.5 |

## 修复内容

1. release-binaries.yml / release-image.yml：删除 provider-gateway 全部残留（cache path、构建步、matrix 腿、workflow_dispatch 输入、Set image name 分支）。
2. release-binaries.yml：matrix 移除 windows-amd64（支持矩阵对齐现实：darwin/linux × amd64/arm64）；Windows 适配立项 BL-0005。
3. Dockerfile + go.mod：Go 1.26.1 → 1.26.5（清 stdlib CVE）。
4. ci.yml：新增 cross-compile 门禁（4 个发布目标全量 `go build`），防矩阵破损再现；gofmt 门禁补 tests/ 目录。
