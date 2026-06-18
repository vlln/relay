---
doc_type: design
title: "内核 I/O:ingress 与 egress"
---

# 内核 I/O:ingress 与 egress

内核运行一个 agent,但它不孤立运行:总有一个 caller 在驱动它、观测它。caller 怎么把指令送进内核,内核怎么把运行结果送出来——这就是 ingress 与 egress。

本文定义这道 I/O 边界:它承载哪些帧、归约到哪些已有原语、以何种语义流动,以及为何它对传输介质保持无关。

## 1. ingress/egress 是 caller 与内核的边界

caller 是接入会话来驱动与观测的外部实体(见 [04-session-and-trace](./04-session-and-trace.md) 第 13 节)。ingress 是 caller → 内核的指令流,egress 是内核 → caller 的结果流。

这道边界不扩张内核的概念。每一类 ingress 都**归约到已有原语**:追加一个轨迹事件、移动活跃叶、或投影读取。egress 则是轨迹生长与流式增量的对外镜像。ingress/egress 是把"对会话的操作"序列化进来、把"会话的演化"序列化出去,而非一组新的内核语义。

## 2. 异步全双工

ingress 与 egress 是两条**并发的**流,而非一问一答的锁步:

- 一个 turn 的产出本质是事件流——推理增量、工具调用、工具结果、回合边界依次涌出。egress 的价值正在于 turn 进行中即可增量观测,而非等整段完成。
- 与此同时,caller 可以中途 steer、abort,或发起查询。这些 ingress 帧与正在涌出的 egress 流**并发**发生在同一通道上。

因此通道是全双工、多路复用的。任何"期待特定响应"的 ingress 帧,靠**关联 id** 认领它的 egress 响应(见第 5 节)——这是并发多路复用的必然,不是风格取舍。把通道做成同步锁步,就得在查询时阻塞 turn 流,等于牺牲并发观测。

"同步查询"可以作为 caller 侧的便利封装(发带 id 的帧、阻塞到回显同 id 的响应),但 wire 层始终是异步全双工。

## 3. ingress:四类帧,各归约到原语

ingress 帧按其归约的原语分四类:

- **驱动** —— `prompt`(idle 时起一个新 turn)、`steer`(turn 进行中注入消息)、`abort`(取消当前 turn)。它们驱动或打断 Worker 循环。
- **变更定义** —— `configure`:携带要改的维度(模型、推理档位、活跃工具集等)。它归约到一个**定义变更事件**(见 [04-session-and-trace](./04-session-and-trace.md) 第 7 节);分维度的多个动作只是表面差异,语义同一,故合一为单一帧。
- **导航** —— `rewind`(回到历史某点)、`fork`(派生独立会话)、`navigate`(切换分支)。归约到移动活跃叶或派生会话(见 [04-session-and-trace](./04-session-and-trace.md) 第 8、9 节)。
- **查询** —— `session_info`、`tree`、`history` 等。归约到投影读取,不改变轨迹。

### 3.1 驱动的时机:prompt、steer、abort

驱动按其与 Worker 循环的关系分三种时机:

- **prompt** —— 内核 idle 时起一个新 turn。
- **steer** —— turn 进行中,把一条消息注入当前循环。steer 不可外移:只有内核知道循环状态,中途注入必须由内核处理。被注入的消息作为**一等轨迹事件**追加进活跃路径——它真实改变了 agent 的后续行为,必须沉淀进轨迹,否则恢复/重放时这段因果无从解释(违背"轨迹是唯一真源",见 [04-session-and-trace](./04-session-and-trace.md) 第 11 节)。
- **abort** —— 取消当前 turn,中断本身记入轨迹,会话保持可恢复(见 [05-execution-loop](./05-execution-loop.md) 第 5 节)。

内核**不设 turn 级排队**。"当前 turn 之后下一句是什么、谁先谁后"不是内核职责:内核只发 turn 边界信号(见第 4 节),idle 时接受 prompt,忙时拒绝(busy)。next-prompt 的排序与多 caller 的公平性,留给 caller 与编排(见第 6 节、[12-orchestration-boundary](./12-orchestration-boundary.md))。

## 4. egress:轨迹镜像 + 流式增量

egress 在统一视角下就是**把轨迹的生长逐事件镜像出去**,叠加可选的流式增量。它分四类:

- **生命周期** —— `ready`(内核就绪、可接受驱动)、`result`(一个 turn 的边界)。caller 据此知道何时 idle、何时可发下一个 prompt。
- **流式产出** —— `message`(归整后的完整消息)、可选的 `stream_event`(推理的 partial 增量)。partial 是镜像之上的可选叠加,caller 可按需订阅。
- **轨迹生长** —— 轨迹上新追加事件的对外镜像。caller 据此观测会话状态的演化。
- **错误** —— 失败如实送出(provider 失败、工具失败、坏帧等),不掩盖。

流式产出与轨迹生长会重叠(一条 assistant 消息既是流式产出、也是轨迹事件)——这正是统一视角所预期的:egress ≈ 轨迹事件流,partial 增量是其上的实时叠加。

## 5. 关联 id

ingress 帧可携带一个 `id`;期待响应的帧,其 egress 响应回显同一 `id`,供 caller 在并发流中认领。

- **查询类** —— 需要 id:响应混在 turn 的 message、result 之间,caller 靠回显的 id 找到属于自己查询的那条。
- **驱动类** —— 不强制:驱动的"响应"是 turn 的事件流本身,经生命周期帧划界,无需逐帧关联。

id 由 caller 生成,内核只回显,不解释其含义。

## 6. 单对端,多 caller 在外

内核是单对端的:它在一条传输通道上与唯一的对端对话,egress 是单一流。

04 第 13 节所说"多个 caller 接入同一会话",在传输上由**外部 broker** 对一条会话做扇出实现,而非内核自身多路复用。这与"内核只运行一个 agent、一次一个 turn"一致:内核不是多路复用器,多 caller 的接入、排序、公平性属于编排,在内核之外(见 [12-orchestration-boundary](./12-orchestration-boundary.md))。

忙时拒绝(busy)正是为串行化 turn,而非复用管道:同一时刻只有一个 turn 在跑,新的 prompt 要么等 idle,要么被拒后由 caller 重试。

## 7. 传输无关

ingress/egress 是**传输无关的帧契约**。契约规定的是帧词汇(第 3、4 节)与异步全双工语义(第 2 节),不规定承载它的介质。

帧底座复用 IPC 的 JSONL 成帧(见 [10-ipc](./10-ipc.md)):caller 与内核之间,以 JSONL 帧,在传输通道上收发。当前承载是 `relay --mode rpc` runtime 进程的 stdin/stdout;承载可换——Unix socket、命名管道等更高效的介质都可承载同一帧契约,而契约一字不改。

换传输不改变第 6 节的单对端立场:即便经 socket,内核仍保持单对端对话,多 caller 仍由 broker 扇出。传输介质决定"管道多高效",不决定"内核是否多路复用"——后者永远是编排侧的事。

## 8. 边界归属

ingress/egress 属于内核与 caller 之间的契约,不属于任何一方的内部实现。

内核对 caller 的唯一假设,是这套帧契约:它收四类 ingress、发四类 egress,以异步全双工流动,经可换的传输承载。caller 是 user 的 CLI、是编排的 broker、还是另一个 agent,内核一无所知。这条边界让内核保持"只运行一个 agent"的纯粹,而驱动与观测它的形态可在内核之外自由演进。
