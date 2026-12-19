--------------------------- MODULE driver_policy ---------------------------
\* Formal model of Layer 1 ToolPolicy execution and crash recovery (ext/driver).
\* Covers three invariants omitted from the pure Layer 0 kernel.tla model:
\*   1. WaveBarrier: A non-ParallelSafe tool never runs concurrently with any other tool.
\*   2. ConcurrencyBound: Active in-flight tools never exceed MaxParallel.
\*   3. ReplaySafeRecovery: After a crash mid-batch, ReplaySafe tools may re-execute
\*      while non-ReplaySafe tools settle directly to "interrupted; outcome unknown".
\*
\* Intentionally decoupled from kernel.tla so Layer 0 stays zero-I/O and small.

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Tools,        \* Finite set of tool call ids, e.g. {1, 2, 3}
    MaxParallel,  \* MaxParallelTools cap (positive Nat)
    ParallelSafe, \* Subset of Tools allowed to run concurrently in a wave
    ReplaySafe    \* Subset of Tools safe to replay after a crash

VARIABLES
    order,        \* Sequence of pending tool call ids in model call order
    cursor,       \* 1-based index of next unstarted call (Len(order) + 1 when done)
    inflight,     \* Set of currently executing tool call ids
    completed,    \* Function: tool id -> {"pending", "done", "unknown"}
    crashed       \* TRUE while recovering from an interrupted turn

vars == <<order, cursor, inflight, completed, crashed>>

Init ==
    /\ order \in [1..Cardinality(Tools) -> Tools]
    /\ \A i, j \in 1..Cardinality(Tools) : i # j => order[i] # order[j]
    /\ cursor = 1
    /\ inflight = {}
    /\ completed = [t \in Tools |-> "pending"]
    /\ crashed = FALSE

\* NextWaveStart selects the next contiguous wave from cursor:
\* either a single serial barrier tool, or up to MaxParallel contiguous ParallelSafe tools.
StartWave ==
    /\ ~crashed
    /\ inflight = {}
    /\ cursor <= Len(order)
    /\ LET head == order[cursor] IN
       IF head \notin ParallelSafe
       THEN /\ inflight' = {head}
            /\ cursor' = cursor + 1
       ELSE \E k \in 1..MaxParallel :
              /\ cursor + k - 1 <= Len(order)
              /\ \A idx \in cursor..(cursor + k - 1) : order[idx] \in ParallelSafe
              /\ inflight' = { order[idx] : idx \in cursor..(cursor + k - 1) }
              /\ cursor' = cursor + k
    /\ UNCHANGED <<order, completed, crashed>>

\* FinishTool records completion of a single in-flight tool (order-independent inside a wave).
FinishTool(t) ==
    /\ ~crashed
    /\ t \in inflight
    /\ inflight' = inflight \ {t}
    /\ completed' = [completed EXCEPT ![t] = "done"]
    /\ UNCHANGED <<order, cursor, crashed>>

\* Crash stops execution mid-turn; all unfinished tools enter recovery.
Crash ==
    /\ ~crashed
    /\ \E t \in Tools : completed[t] = "pending"
    /\ inflight' = {}
    /\ crashed' = TRUE
    /\ UNCHANGED <<order, cursor, completed>>

\* Recover settles each pending tool according to ReplaySafe.
RecoverTool(t) ==
    /\ crashed
    /\ completed[t] = "pending"
    /\ IF t \in ReplaySafe
       THEN completed' = [completed EXCEPT ![t] = "done"]
       ELSE completed' = [completed EXCEPT ![t] = "unknown"]
    /\ UNCHANGED <<order, cursor, inflight, crashed>>

FinishRecovery ==
    /\ crashed
    /\ \A t \in Tools : completed[t] # "pending"
    /\ crashed' = FALSE
    /\ cursor' = Len(order) + 1
    /\ UNCHANGED <<order, inflight, completed>>

Next ==
    \/ StartWave
    \/ \E t \in Tools : FinishTool(t)
    \/ Crash
    \/ \E t \in Tools : RecoverTool(t)
    \/ FinishRecovery
    \/ (cursor > Len(order) /\ ~crashed /\ inflight = {} /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars

\* --- Safety Invariants ---

TypeOK ==
    /\ inflight \subseteq Tools
    /\ \A t \in Tools : completed[t] \in {"pending", "done", "unknown"}
    /\ crashed \in BOOLEAN

ConcurrencyBound ==
    Cardinality(inflight) <= MaxParallel

WaveBarrier ==
    \A t \in inflight :
        t \notin ParallelSafe => inflight = {t}

ReplaySafeRecovery ==
    \A t \in Tools :
        completed[t] = "unknown" => t \notin ReplaySafe

DoneImpliesQuiescent ==
    (\A t \in Tools : completed[t] # "pending") => inflight = {}

=============================================================================
