---
doc_type: design
title: "Hook 契约"
---

# Hook 契约

Hook 是 agent 在执行循环的固定时机上插入的干预。它们让 agent 定义能够介入循环——注入上下文、改写数据、阻断动作、裁决停止——而无需内核内置任何特定策略。

本文定义 hook 的介入点、统一的输入输出信封、多 hook 如何协作,以及失败如何处置。契约形态参考 Claude Code 的 hook 设计:无 relay 哲学强制处,采用其命名与 schema;有强制处(内核中立、Loop 取向),才偏离。

## 1. Hook 是声明式的干预

循环的骨架是固定的(见 [05-execution-loop](./05-execution-loop.md))。但 agent 常需要在循环的关键点插入自己的逻辑:会话开始时注入初始上下文、输入接纳后改写或注入、工具执行前审查、结果上报前过滤、压缩前调整。

这些逻辑若内置进内核,内核就承载了特定 agent 的策略,不再中立。Hook 把它们外置:每个介入点是一个声明在 profile 组件、实现在外部进程的干预。内核到达介入点时调用 hook,把当前数据交给它,接受它的回应。

Hook 与 Claude Code 的取向不同。CC 的 hook 偏 UI 与工作流(通知、权限弹窗、子 agent 跟踪);relay 的 hook 偏内核与循环——它操作的是上下文、循环控制流、轨迹投影。因此 relay 只取 CC 中与循环相关的介入点,舍弃 UI 与编排类事件。

## 2. 介入点

循环暴露七个 hook 时机,命名对齐 Claude Code:

- **SessionStart** —— caller 接入会话、首个 turn 前。注入 run 级临时上下文。`source` 区分首次激活(`startup`)与接入既有会话(`resume`)。
- **UserPromptSubmit** —— 输入被接纳、投影前。注入上下文、改写或阻断输入。
- **PreToolUse** —— 执行某个工具前。改写参数,或阻断这次调用。默认放行。
- **PostToolUse** —— 工具返回后。改写结果、标记错误、追加上下文。
- **Stop** —— 一轮工具执行后。裁决会话是否就此停止。
- **PreCompact** —— 压缩前。调整触发阈值、保留量、提示词,或整段覆盖摘要(见 [13-compaction](./13-compaction.md))。
- **SessionEnd** —— caller 离开会话。仅作清理,输出被忽略。

SessionStart/SessionEnd 标记 caller 接入与离开这一 run 级边界,不是 agent 实例化(实例化落为会话根事件,见 [04-session-and-trace](./04-session-and-trace.md) 第 12 节)。它们注入的上下文只进本次 run 的上下文窗口,不沉淀进时间线。

这七个点是 hook 能介入的全部位置。介入面固定,使循环行为可预测,而干预集中、可声明。

relay 不含 CC 的 UI 与编排类事件(通知、权限请求、MCP elicitation、子 agent 与任务跟踪、worktree、文件变更):relay 无 UI、无内置权限系统,子 agent 编排在内核之外(见 [12-orchestration-boundary](./12-orchestration-boundary.md))。

## 3. 输入信封

每次调用,内核以一个 JSON 对象交给 hook(经 [10-ipc](./10-ipc.md) 的 JSONL 帧,一帧一行)。信封含公共字段加事件特定字段,公共字段对齐 CC,字段名一律 snake_case:

```json
{
  "hook_event_name": "PreToolUse",
  "session_id": "01J...",
  "cwd": "/abs/project/path"
}
```

- `hook_event_name` —— 介入点名,见第 2 节七个值之一。
- `session_id` —— 会话标识。
- `cwd` —— 会话工作目录。

事件特定字段平铺在同一对象上:

| 介入点 | 附加输入字段 |
|---|---|
| SessionStart | `source`(`startup`/`resume`) |
| UserPromptSubmit | `prompt`(本次输入文本) |
| PreToolUse | `tool_name`、`tool_input`(对象) |
| PostToolUse | `tool_name`、`tool_input`、`tool_response`、`is_error`(bool) |
| Stop | `stop_hook_active`(bool)、`last_assistant_text` |
| PreCompact | `trigger`(`auto`/`manual`)、`messages_to_summarize`(数组)、`first_kept_id`、`tokens_before`(数值)、`previous_summary` |
| SessionEnd | `reason` |

## 4. 输出 schema

hook 在 stdout 返回一个 JSON 对象,字段对齐 CC 的 `decision` / `hookSpecificOutput` / `continue` 族。输出键用 camelCase(对齐 CC 输出惯例)。空对象 `{}` 表示不干预。

**通用字段(任意介入点可返回):**

- `continue`(bool)—— `false` 终结整个 turn,覆盖一切事件决策。
- `systemMessage`(string)—— 给用户的提示文本。

**各介入点专有输出:**

| 介入点 | 可返回字段 | 效果 |
|---|---|---|
| SessionStart | `hookSpecificOutput.additionalContext` | 注入初始上下文 |
| UserPromptSubmit | `decision:"block"` + `reason` | 擦除输入 |
| | `updatedPrompt` | 改写输入文本 |
| | `hookSpecificOutput.additionalContext` | 注入上下文 |
| PreToolUse | `hookSpecificOutput.permissionDecision`(`allow`/`deny`)+ `permissionDecisionReason` | 放行 / 阻断 |
| | `hookSpecificOutput.updatedInput`(对象) | 改写工具参数 |
| PostToolUse | `hookSpecificOutput.updatedToolResponse` | 改写结果 |
| | `hookSpecificOutput.isError`(bool) | 改写错误标记 |
| | `hookSpecificOutput.additionalContext` | 追加上下文 |
| Stop | `decision:"block"` + `reason` | 强制继续(否则允许停止) |
| PreCompact | `reserveTokens` / `keepRecentTokens`(数值) | 调整触发阈值与保留量 |
| | `summaryPrompt` / `handoffTemplate` | 调整提示词 |
| | `summary` | 整段覆盖摘要(否则走内核默认) |
| SessionEnd | (输出忽略) | 仅清理 |

无 hook 时的缺省:PreToolUse 放行,Stop 允许停止,PreCompact 走内核默认压缩。

Hook 的影响严格限定在它所在介入点的数据上。它改不了轨迹中的既有事件,看不到完整会话历史,触不到内核内部状态。

## 5. 退出码

退出码语义对齐 CC:

- **0** —— 成功,stdout 解析为 JSON 输出。
- **2** —— 阻断错误,stdout 忽略,stderr 喂回循环(对应介入点的阻断动作,如 PreToolUse 阻断这次调用)。
- **其他** —— 非阻断错误,按 hook 声明的失败策略处置(见第 9 节)。

JSON 输出与 exit 2 是两条通道:hook 二选一,不混用。

## 6. 序号:并行层与串行链

同一介入点可声明多个 hook,每个携带序号。序号是依赖层,不是优先级:

- **同序号并行** —— 声明彼此无依赖,可并发执行。
- **跨序号串行** —— 高序号 hook 看到低序号层合并后的结果,前层喂后层。

并行要求合并结果与完成顺序无关,因而同序号 hook 的输出按类型可交换地合并:

- **决策类**(permissionDecision、Stop 的 decision、continue)—— 按严格度归约:`deny > ask > allow`。任一 `deny` 即短路终结,后续 hook 不再执行,与到达顺序无关。
- **上下文注入类**(additionalContext)—— 按 hook 名排序拼接,结果确定。
- **数据改写类**(updatedInput、updatedToolResponse、updatedPrompt)—— 同一序号内同一字段至多一个 hook 改写。两个并行 hook 改写同一字段时,第一个写入者生效,后续写入被记录为 advisory 错误并跳过;改写不同字段则各自生效。

数据改写冲突只能在运行期检测——hook 是不透明进程,内核无法静态预知它改哪个字段(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 5 节)。冲突不中止操作,而是记录 advisory 错误,保留第一个写入的值。

relay 在此与 CC 不同:CC 同事件并行(其 hook 多为旁路副作用)。relay 用序号分层,使「过滤→审计→改写」这类有依赖的上下文变换能按序叠加,同时允许无依赖者并行。

## 7. Matcher

PreToolUse 与 PostToolUse 的 hook 可声明 matcher,按工具名筛选触发,对齐 CC。因 profile 是编译产物,matcher 指向的工具在物化时即被校验:指向不存在的工具,profile 编译报错(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 5 节)。

## 8. 声明:hooks.json

Hook 声明在组件目录的 `components/<name>/hooks.json`。结构按 slot 归集,每个 slot 下是一组具名 hook:

```json
{
  "hooks": {
    "PreToolUse": {
      "guard": {
        "command": "/path/to/guard",
        "args": [],
        "env": {},
        "cwd": ".",
        "matcher": "bash|write",
        "order": 1,
        "onFail": "block",
        "timeoutSec": 30
      }
    }
  }
}
```

每个 hook 条目的字段:

- `command` / `args` / `env` / `cwd` —— 进程启动规格。路径相对组件目录,物化时归一(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 4 节)。
- `matcher` —— 仅 PreToolUse / PostToolUse 有效,按工具名筛选(见第 7 节)。
- `order` —— 执行序号,决定并行层与串行链(见第 6 节)。缺省按条目名排序。
- `onFail` —— 失败策略,`block` 或 `ignore`(见第 9 节)。
- `timeoutSec` —— 调用超时,内核到期终止该 hook(见 [10-ipc](./10-ipc.md))。

物化时各组件的 hooks.json 按 slot 合并为一份,序号在合并后全局生效(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 4 节)。slot 名、matcher 指向、进程规格均在编译期校验。

## 9. 失败处置

Hook 在独立进程中运行,可能失败:输出无法解析、进程崩溃、超时。每个 hook 声明其失败策略:

- **阻断式** —— 失败即视为干预失败,中止当前介入点对应的动作。
- **忽略式** —— 失败被记录,循环继续,采用 hook 介入前的原始数据。

无论哪种,失败都被如实记录。策略的选择取决于这个 hook 是"必须成功的守卫"还是"尽力而为的增强"。

## 10. 隔离与归属

Hook 是外部进程,与内核、与彼此隔离:访问不到内核内存,崩溃不波及循环。信任边界即进程边界。

Hook 属于 agent 定义引入的干预,声明在组件、运行在内核之外。内核对它的唯一假设,是介入点的数据契约。Hook 用什么语言实现、做什么判断,都在进程内部。这条边界让 agent 能定制循环行为,而内核的循环骨架保持不变、保持中立。
