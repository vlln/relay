---
doc_type: design
title: "Agent Profile 契约规范"
---

# Agent Profile 契约规范

Agent profile 是一个 agent 的完整定义。本文定义这份契约:一个 agent 由哪些文件构成、它们如何组织、内核如何把它加载成一个可运行的 agent。

这份契约是运行时中立的——它只规定文件的结构与语义,不规定解释它的程序用什么语言、如何实现。

profile 是声明,会话是实例。profile 描述一个 agent 是谁、拥有什么;会话是这份声明被绑定、开始运行后的一次存在(见 [04-session-and-trace](./04-session-and-trace.md))。同一份 profile 可以物化、绑定出多个互不相关的会话。本文只谈声明这一侧。

## 1. 定义根:一个目录

一个 agent profile 是一个目录。这个目录是 agent 身份的完整载体:读完这个目录,就读到了这个 agent 的全部——它是谁、如何推理、拥有哪些能力、如何行为。

```
<agent>/
├── agent.json          # 根元数据(可选,含 extends 与 skills 引用)
├── model.json          # 推理配置
├── SYSTEM.d/           # 系统提示片段
│   ├── 00-*.md
│   └── NN-*.md
├── components/         # 能力声明
│   └── <name>/
│       ├── tools.json
│       ├── hooks.json
│       └── mcps.json
└── prompts/            # 被引用的提示文件(可选)
```

skill 不内嵌在 profile 里:profile 只在 agent.json 声明 skill 引用,本体由 relay 集中存储(见 [09-skill](./09-skill.md))。

契约的核心原则是**约定优于配置**:组件的身份由它在目录中的路径表达,组件的入口由约定的文件名表达。系统不引入额外的 manifest 层来重复声明目录已经表达的东西。

profile 的 authoring 形态也可以是单个 `.md` 文件:其 frontmatter 提供根元数据,其正文作为系统提示片段。内核加载时将其规范化为上述目录语义。

单文件形态保持最小:frontmatter 只取 `name`、`description`、`extends`、`model`、`skills`,正文作系统提示。它服务轻量 agent。需要更丰富的定义(多 component、多 SYSTEM.d 片段)时,使用目录形态——目录是单文件的 fallback,两种形态语义一致、可互相 extends。

## 2. 根元数据:agent.json

`agent.json` 声明 profile 的根级元数据。它是可选的;缺省时,agent 的名字取目录名。它的实际承重字段是 `extends`——没有继承、名字用目录名时,目录无需 agent.json。

字段:

- `name` —— agent 标识符。
- `description` —— 用途说明。
- `version` —— 版本。
- `extends` —— 继承的父 profile 名(见第 7 节)。

根元数据描述 agent 是谁,不描述它如何运行。运行相关的配置在 model.json 与各 component 中。

字段匹配遵循一条原则:**对不认得的字段宽容,对认得但错了的字段严格**。agent.json 出现内核不认得的字段(例如借自其他系统的字段),被忽略而非报错——这保证一份多带字段的定义仍可加载。但认得的字段若引用错误(extends 指向不存在的父、缺失必需的 model 等),则报错(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 5 节)。

## 3. 推理配置:model.json

`model.json` 声明 agent 如何推理。它是面向 agent 的模型选择契约,不暴露真实 HTTP 端点、密钥或部署路由。

```json
{
  "model": "reasoning-large",
  "options": {
    "maxTokens": 4096,
    "reasoning": { "enabled": true, "effort": "high", "display": "summary" }
  },
  "compaction": { "reserveTokens": 16384, "keepRecentTokens": 20000 }
}
```

- `model` —— 模型别名。真实协议、端点、凭据由运行时模型注册表解析,profile 只引用一个别名。
- `options` —— 模型行为偏好:token 上限、采样、推理档位、缓存等。
- `compaction` —— 压缩的阈值与保留量。压缩是内核管理有限上下文的机制(见 [13-compaction](./13-compaction.md)),这些参数是它的配置;`PreCompact` hook 可在压缩时进一步调整。

profile 只声明"用哪个模型、以什么偏好"。"这个别名对应哪个真实 HTTP target、走哪种标准协议",属于部署级模型注册表的职责,不属于 profile。内核只按注册表解析出的单一 target 调用少量标准 HTTP 协议(见 [06-model-runtime](./06-model-runtime.md))。这条边界保证 agent 定义与具体部署解耦。

## 4. 系统提示:SYSTEM.d/

`SYSTEM.d/` 以片段形式声明 agent 的系统提示。

- 每个片段是一个 `.md` 文件,文件名以数字序号前缀排序(如 `00-identity.md`、`10-security.md`)。
- 内核在物化时按文件名升序读取片段,顺序拼接为单一系统提示。

片段化的目的是可组合:agent 的身份、安全约束、环境说明、行为指南各自独立成段,便于在继承中分层覆盖,也便于人类不写代码即可调整 agent 的某一方面。

## 5. 能力声明:components/

`components/` 是 agent 能力的声明区。每个子目录 `components/<name>/` 是一个 component——一组相关能力的集合。

component 通过约定的文件名声明不同类型的能力:

- `tools.json` —— 工具运行时与工具(见第 5.1 节)。
- `hooks.json` —— 生命周期 hook(见 [08-hook](./08-hook.md) 第 8 节)。
- `mcps.json` —— MCP server,遵循 Claude Code 的 MCP 形状(见第 5.2 节)。

component 的名字是它的身份;同名 component 在继承中作为整体被覆盖(见第 7 节)。一个 agent 暴露给环境的能力面,就是它所有 component 的并集。

### 5.1 工具声明:tools.json

`tools.json` 声明一个或多个工具运行时,以及每个运行时提供的工具。

```json
{
  "toolRuntimes": {
    "<runtime-name>": {
      "type": "resident-jsonl",
      "command": "/path/to/run",
      "args": [],
      "env": {},
      "tools": {
        "<tool-name>": {
          "description": "...",
          "parameters": { "type": "object", "properties": {} }
        }
      }
    }
  }
}
```

- `type` —— 运行时类型。`resident-jsonl` 表示一个经 JSONL 通信的长驻进程。
- `command` / `args` / `env` —— 如何启动这个运行时进程。
- `tools` —— 这个运行时提供的工具集。每个工具声明它的描述与参数 schema。审批不在此声明——它不是内核概念,而是 `PreToolUse` hook 的一种实现(见 [07-tool](./07-tool.md) 第 5 节)。

工具的实现是 `command` 指向的外部进程。profile 只声明"存在这样一个工具、如何启动它的运行时、它接受什么参数"。工具做什么、如何做,在那个进程里,不在 profile,也不在内核。这正是文件契约的核心:能力以进程形式接入,以声明形式被引用。

工具参数 schema 借鉴主流形状(JSON Schema),降低 agent 与现有生态的对接成本。

### 5.2 MCP 声明:mcps.json

`mcps.json` 声明一个或多个 MCP server,遵循 Claude Code 的 `mcpServers` 形状。

```json
{
  "mcpServers": {
    "<server-name>": {
      "type": "stdio",
      "command": "/path/to/server",
      "args": [],
      "env": {}
    },
    "<http-server>": {
      "type": "http",
      "url": "https://mcp.example.com/mcp",
      "headers": {}
    }
  }
}
```

- `type` —— 传输类型:`stdio`(本地进程)、`http`、`sse`。
- stdio:`command` / `args` / `env` —— 如何启动 server 进程。
- http / sse:`url` / `headers` —— 如何连接远端 server。

与 tools.json 的根本区别:mcps.json **只声明连接,不声明 tool**。MCP server 提供哪些 tool,在连接后经 MCP 协议运行时发现,而非静态写在 profile 里(见 [07-tool](./07-tool.md) 第 8 节)。这是 tool 的两种暴露范式:tools.json 静态声明,mcps.json 连接 + 运行时发现。

MCP server 提供的 tool 以 `mcp__<server>__<tool>` 命名,与原生 tool 在循环中同等对待。

## 6. 技能:skills 引用

profile 通过 agent.json(或单文件 frontmatter)的 `skills` 字段声明它引用哪些技能。技能本体不在 profile 内,而由 relay 集中存储,按名经三层发现解析(见 [09-skill](./09-skill.md))。

每个引用是一个名字(从 store 解析),或一个对象(名字 + 可选 path + 可选 preload)。物化时内核解析引用,生成技能注册表(name、description、location)并追加到系统提示——默认渐进披露(只入清单),标记 preload 的注入全文。技能的完整契约见 [09-skill](./09-skill.md)。

## 7. 继承:extends

一个 profile 可以通过 `agent.json` 的 `extends` 字段继承另一个 profile,形成 overlay 链。

```json
{ "name": "my-agent", "extends": "base" }
```

继承语义:

- **单链 overlay** —— `extends` 指向单个父 profile,父可再 extends 其祖先,形成一条线性链(如 `my-agent → base`)。
- **后者覆盖前者** —— 内核从链的根端到子端依次叠加 overlay。子 profile 的声明覆盖父 profile 的同名声明。
- **跨层解析** —— 父名在完整的发现搜索路径中解析,不限定与子同层(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 2 节)。项目级 profile 可以 extends 用户级或系统级的 profile。

各类内容的合并规则:

- **根元数据 / model.json** —— 子 profile 的字段覆盖父 profile 的字段。
- **SYSTEM.d/ 片段** —— 各 overlay 的片段汇入同一序号空间,按文件名排序合并。子 profile 可通过相同序号文件名覆盖父片段,或新增片段。
- **component** —— 以 component 名为单位。子 profile 定义同名 component 时,**整体替换**父 profile 的该 component,不做内部合并。要在父能力基础上增改,应在子 component 中重新声明完整内容。

整体替换而非深度合并,是为了让继承的结果可预测:一个 component 的内容,只来自定义它的那一个 overlay。

## 8. 物化:从源 profile 到有效 profile

内核在会话创建时,把源 profile 物化为有效 profile(effective profile)——一份展平的、可直接运行的定义。

物化过程:

1. 解析 `extends` 链,得到从根到子的 overlay 序列。
2. 按序叠加各 overlay:合并元数据、model 配置、component、技能。
3. 按序号合并并编译 SYSTEM.d/ 片段为单一系统提示,并追加可用技能列表。
4. 将结果写入有效 profile 缓存,以内容哈希为键。

有效 profile 的性质:

- **展平** —— 不再包含 `extends` 或分散的片段;继承与片段已被解析为最终内容。
- **可缓存** —— 以内容哈希为键。相同的源 profile 与继承链产生相同的有效 profile,可被多个会话共享。
- **会话绑定** —— 会话在创建时绑定到一份有效 profile。源 profile 此后变化,不影响已存在的会话。

## 9. 声明式原则

profile 描述 agent 拥有什么能力、应当如何行为,不描述 agent 在运行时具体做什么。

profile 应当包含:

- 能力声明(有哪些工具、hook、技能)。
- 行为指南(系统提示)。
- 资源配置(用哪个模型、以什么偏好)。

profile 不包含:

- 执行逻辑(具体做什么由 agent 在运行时推理决定)。
- 运行时状态(状态属于会话,不属于定义)。
- 能力的实现(实现在 `command` 指向的外部进程里)。

这条原则使 profile 始终是一份可被静态读懂的定义,而非需要执行才能理解的程序。

## 10. 正交原语,而非元定义

契约会持续遇到新的内容类型:skill 之外,可能还有 design、memory、知识库等。一种诱惑是引入元定义层——一份"定义如何定义"的 manifest,让 agent 自行声明它有哪些类型、各类型如何加载。这条路被拒绝。

元定义会摧毁契约的两个根本性质。其一,profile 不再可被静态读懂:要知道一个目录是什么,得先解释它自带的元定义,再据此解释其余——读一份定义变成跑一个解释器。其二,内核退化为"解释解释器的解释器":它不再面对固定的原语,而要先理解 agent 给出的类型系统,再理解 agent。内核的中立由此失去落点。

替代方案是收缩内核认得的概念,直到它们正交且最小。内核只认三类原语:

- **系统注入源** —— 任何最终汇入系统提示的内容源。SYSTEM.d 片段是系统注入源,skill 注册表也是——它把可用技能列表追加到系统提示。
- **组件** —— 任何经 IPC 接入的外部能力。tool、hook、mcp 都是组件,形态各异但都归于"经进程边界提供能力"。
- **模型配置** —— agent 如何推理的声明,即 model.json。

新类型不扩张内核,而是归约到这三者之一。memory 若是注入进上下文的内容,它是一个系统注入源;design 若是一份被引用的资料,它落在 skill 同类的注入源里;一种新的外部能力,它是一个组件。内核的原语不增,新类型经由约定的目录与文件名接入,内核照旧只认这三类。

正交原语让契约可扩展而内核表面积恒定:增加表达力的代价是新的约定,不是新的内核语义。这与第 9 节的声明式原则一致——定义始终是可被静态读懂的数据,不含需要执行才能理解的元层。

## 11. 中立性

本契约只规定文件的结构与语义。它不规定:

- 解释这份契约的内核用什么语言实现。
- tool、hook 进程用什么语言实现。
- 运行时模型注册表如何由部署环境生成或分发。
- 内核如何在内部表示加载后的 profile。

同一份 agent profile,可被任何遵循本契约的内核加载。profile 是 relay 的核心资产,内核是它的一种实现。
