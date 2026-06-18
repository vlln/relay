  目标
  把当前 TurnRunner 中混杂的职责拆成清晰的 kernel loop 分层，让 relay 的核心更接近：

  project context -> call provider -> append assistant -> execute tools -> append observations -> decide next step

  同时保留 relay 的根本设计：agent 由文件契约定义，provider/tool/hook 是外部进程，事件轨迹是真源，kernel 不内置 agent 身份。

  非目标
  不改 profile 文件契约，不改 provider/tool/hook 的外部语义，不改 session/event log 格式，不引入 pi 的产品层抽象，不把外部进程扩展改成插件代码，不做多 agent 编排。

  当前架构说明
  `cmd/relay-kernel` 已不再是当前目标入口。relay runtime 现在由
  `cmd/relay` 提供；外部 frontend/caller 通过 `relay --mode rpc` 使用
  JSONL ingress/egress。下方早期文字中的 `cmd/relay-kernel` 表述只代表
  历史快照，不是当前实现目标。

  阶段 1：明确核心边界
  梳理并冻结当前行为：

  - `cmd/relay` runtime 行为保持等价。
  - JSONL ingress/egress 行为不变。
  - session resume/fork/history/tree/edit 行为不变。
  - provider stream 事件、assistant message、tool result 写入格式不变。
  - hook 时机与 payload 语义尽量保持兼容。
  - compaction 行为保持等价。
  - refresh / exit 这类现有行为先不移除，只标注其归属问题。

  产出：一份“loop 行为快照”测试清单，作为后续重构保护网。

  阶段 2：拆出 Provider Request Projection
  当前 ProviderProtocol.BuildRequest() 不应属于 provider。重构为：

  ContextProjector / RequestBuilder
    - 读取 system prompt
    - 从 event log 投影 context messages
    - 注入 session start run context
    - 应用 runtime model/options state
    - 应用 compaction handoff
    - 组装 neutral ProviderRequest

  Provider
    - Generate(ctx, request)
    - ModelMetadata(model)

  目标文件变化大致是：

  - 从 internal/provider/adapter.go 移出 BuildRequest() 相关逻辑。
  - 在 internal/session 或新的 internal/kernel 下建立 request projector。
  - contracts.ProviderProtocol 去掉 BuildRequest() / NextResponse()，保留更纯的 Generate() / ModelMetadata()。
  - 测试从 provider 包迁移到 projector/session 包。

  阶段 3：引入 Core Loop 抽象
  建立一个更低层的 loop 模型，让它不关心 workspace、文件路径、hook 脚本发现、stdin、CLI。

  建议接口形态：

  type Loop struct {
      Projector    ContextProjector
      Provider     Provider
      Tools        ToolExecutor
      Policy       TurnPolicy
      Recorder     TurnRecorder
  }

  func (l *Loop) Run(ctx context.Context) (LoopResult, error)

  职责划分：

  - ContextProjector：构造 provider request。
  - Provider：执行模型调用。
  - ToolExecutor：执行工具调用。
  - TurnPolicy：处理 pre-tool、post-tool、should-stop、特殊停止策略。
  - TurnRecorder：把 assistant/tool/error 结果追加到事件轨迹。
  - Loop：只负责状态机。

  核心 loop 的行为保持：

  for {
    req = project()
    resp = provider.generate(req)
    record assistant
    toolCalls = extract(resp)

    if no tool calls:
      decision = policy.afterTurn(...)
      return / continue

    for each tool call:
      prepared = policy.beforeTool(...)
      result = tools.execute(prepared)
      result = policy.afterTool(...)
      record tool result
  }

  阶段 4：TurnRunner 退化为 Adapter
  TurnRunner 先保留对外 API：

  - ExecuteTurn()
  - Abort()
  - Steer()
  - InvokeUserPromptSubmit()
  - hook error recorder

  但内部委托给新的 Loop。

  TurnRunner 只负责：

  - 装配 loop dependencies。
  - 管理当前 turn 的 cancel/steer context。
  - 适配现有 hook scripts。
  - 维持旧测试和 engine 调用兼容。

  这样可以避免一次性改动 KernelEngine、stdin worker、CLI。

  阶段 5：Hook Policy 化
  把当前散落在 TurnRunner 里的 hook 方法整理成 HookPolicy：

  - UserPromptSubmit
  - PreToolUse
  - PostToolUse
  - ShouldStop
  - SessionStart
  - SessionEnd
  - PreCompact 暂时可保留在 compaction 侧，但接口风格对齐

  重点是：hook 仍然是外部脚本，payload 兼容现有行为；只是 Go 内部不再让 loop 直接知道 hook 脚本细节。

  阶段 6：Tool Execution Adapter 化
  当前 SessionToolRegistry 可以继续存在，但对 core loop 暴露更小接口：

  type ToolExecutor interface {
      Execute(ctx context.Context, call ToolCall) ToolResult
  }

  并把这些事情从 loop 中移出：

  - tool args normalization
  - unknown tool behavior
  - resident runtime 调用
  - tool result error 标记
  - post-tool additional context 拼接策略

  功能不变，只是边界更清晰。

  阶段 7：Recorder / Event Sink 抽象
  把事件追加从 loop 主体中抽出来：

  type TurnRecorder interface {
      AppendAssistant(response ProviderResponse) (AssistantSnapshot, error)
      AppendToolResult(call ToolCall, result ToolResult) error
      AppendFailure(reason string, err error, diagnostics map[string]any) error
  }

  这能保证 loop 不直接拼 map[string]any，减少事件格式散落。

  外部事件格式不变，内部可以逐步 typed 化。

  阶段 8：整理特殊控制语义
  现有 refresh / exit 行为先保持，但应移动到 TurnPolicy，不留在 core loop 里。

  目标不是立刻删除，而是让 core loop 不直接理解这些字符串。后续如果要把它们变成 caller protocol 或 hook 行为，会容易很多。

  阶段 9：测试迁移与保护
  每阶段都跑现有测试，并补核心抽象测试：

  - no-tool assistant turn stops correctly
  - tool call loops back into provider
  - multiple tool calls preserve order
  - provider error writes assistant failure
  - tool error writes tool result
  - pre-tool block writes error tool result
  - post-tool rewrite preserved
  - should-stop hook preserved
  - steer cancels current provider/tool step and injects user message
  - compaction before provider turn preserved
  - session start run context still injected but not persisted
  - runtime model/options still reflected in provider request

  重构完成后应至少跑：

  go test ./...

  建议的执行顺序
  我会按这个顺序做，风险最低：

  1. 增加/确认行为保护测试。
  2. 提取 ContextProjector，清理 provider boundary。
  3. 引入 Loop，但先只让 TurnRunner.ExecuteTurn() 调它。
  4. 提取 HookPolicy。
  5. 提取 TurnRecorder。
  6. 提取 ToolExecutor adapter。
  7. 最后清理命名、接口、文档对齐。

  最终期望结构
  重构后核心结构应接近：

  internal/session/
    engine.go              # session bootstrap + caller integration
    runner.go              # turn adapter: cancel/steer/wiring
    loop.go                # pure provider-tool loop
    projector.go           # event log -> ProviderRequest
    recorder.go            # ProviderResponse/ToolResult -> event log
    hook_policy.go         # hook-backed TurnPolicy
    tool_executor.go       # SessionToolRegistry adapter

  internal/provider/
    adapter.go             # external provider gateway only

  一句话总结：
  这次重构应该把 relay 的 loop 从“会话实现的一段过程代码”提升为“kernel 的核心状态机”，但不改变任何外部能力和行为。
