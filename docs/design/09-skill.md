---
doc_type: design
title: "Skill 契约"
---

# Skill 契约

Skill 是 agent 可调用的一份能力知识:一段指令文档,加上它附带的脚本与资料。relay 不重新定义 skill——它兼容并支持公开的 SKILL.md 规范(参考 Claude Code 的 skill 形态),只规定 skill 如何被 agent 声明、如何被内核解析与注入。

本文定义 skill 的归属(系统注入源)、存储与发现、声明形态、以及渐进披露与预加载。

## 1. Skill 是系统注入源

在正交原语里(见 [02-agent-profile](./02-agent-profile.md) 第 10 节),skill 归于**系统注入源**:它最终汇入系统提示。内核不把 skill 当成一类新的内核概念,而是把它解析成注入系统提示的内容。

skill 的本体是一个目录,以 `SKILL.md` 为入口,可附带脚本、参考资料、模板等资源。SKILL.md 的 frontmatter 至少提供 `name` 与 `description`,正文是 agent 调用该 skill 时遵循的指令。

relay 读 SKILL.md 时只取 `name` 与 `description` 生成清单(预加载时取正文)。规范中其余字段(slash-command、参数提示等面向其他系统的字段)被忽略而不报错——relay 支持 skill 规范,不重新定义它(对齐第 [02-agent-profile](./02-agent-profile.md) 节的容错原则)。

## 2. 声明引用,本体集中存储

skill 不内嵌在 profile 里。profile 只**声明引用**;skill 本体由 relay 统一存储与管理。

这与 agent=数据 的引用而非内嵌一致:profile 声明它要哪些 skill,不把 skill 全文塞进自身。同一个 skill 可被多个 agent 引用,无需各自拷贝;skill 作为可共享、可独立更新的单元存在。

skill 本体存于 store,按名组织,走三层发现(与 profile 一致,见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 2 节):

- **项目级** —— `.relay/skills/<name>/`
- **用户级** —— `~/.relay/skills/<name>/`
- **系统级** —— 系统范围的 skills 目录

按名解析时高层命中即止:项目级覆盖用户级,用户级覆盖系统级。

<!-- CHUNK -->

## 3. 内核解析,安装在外

内核只解析 store 内已存在的 skill。物化时,内核按声明的引用在 store(或显式路径)解析定位 skill,生成注册表条目并注入系统提示。

把 skill 从安装源(git、marketplace 等)拉进 store,是 CLI 与工具的职责,不在内核内——如同编排在内核之外(见 [12-orchestration-boundary](./12-orchestration-boundary.md))。内核不碰网络、不碰安装,只面对「声明的引用 → store 解析 → 注入」。这保持内核最小:它认得引用与 store,不认得分发。

## 4. 声明形态

skill 引用以 `skills` 字段声明,两种 profile 形态语义一致。每项引用是一个名字(从 store 解析),或一个对象(名字 + 可选 `path` + 可选 `preload`):

目录形态,`agent.json`:

```json
{
  "name": "my-agent",
  "skills": [
    "code-review",
    { "name": "deploy-runbook", "preload": true },
    { "name": "local-notes", "path": "./skills/local-notes" }
  ]
}
```

单文件形态,frontmatter:

```yaml
skills:
  - code-review
  - name: deploy-runbook
    preload: true
```

- 纯名字 —— 从三层 store 解析。
- `path` —— 显式本地路径,绕过 store 查找。声明时可选。
- `preload` —— 见第 6 节。

继承下,`skills` 引用列表沿 overlay 链按名并集,子 profile 可覆盖同名引用(见 [02-agent-profile](./02-agent-profile.md) 第 7 节)。

## 5. 渐进披露

默认情形下,skill 以渐进披露注入:系统提示只承载一份**清单**(每个可用 skill 的 name、description、location),不含 SKILL.md 全文。agent 据清单知道有哪些 skill、在哪;需要时再读取该 skill 的全文与资源。

渐进披露使大量 skill 可被 agent 知晓而不撑爆上下文:常驻的只是轻量清单,全文按需载入。这是 skill 规范的核心设计,relay 遵循之。

## 6. 预加载

引用可标 `preload: true`,使该 skill 的 SKILL.md 全文在物化时即注入系统提示,而非只进清单。

预加载服务那些 agent 几乎总要用、值得常驻的 skill。它以单个引用为粒度:未标的 skill 仍走渐进披露,标了的进全文。这让 agent 定义在「全文常驻」与「按需载入」之间按 skill 取舍。

## 7. 边界归属

skill 属于 agent 定义引入的知识,经声明引用、由 relay 集中存储。

内核对 skill 的假设仅限:它是一个以 SKILL.md 为入口的目录,提供 name 与 description。skill 做什么、附带什么脚本资源、用什么实现,都在 skill 内部。这条边界让 agent 的知识面可经共享 store 自由扩展,而内核只做解析与注入,表面积不变。
