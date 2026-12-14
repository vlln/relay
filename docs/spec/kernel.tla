------------------------------ MODULE kernel ------------------------------
(*
 * Formal TLA+ specification of the Relay v3 Layer 0 effect-yielding microkernel.
 * Models the 2-state Worker (Idle | Running), ordered Mailbox, append-only
 * causal trace tree (events.jsonl), 4 verbs (append, run, abort, checkout),
 * awaiting_tool effect yield, and crash-reopen self-healing.
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    MaxEntries,     \* Bound on committed trace entries for finite TLC exploration
    MaxMailbox      \* Bound on queued mailbox entries

VARIABLES
    state,          \* "Idle" | "Running"
    runReq,         \* BOOLEAN: run requested while Running
    mailbox,        \* Seq of entry kinds ("user" | "compaction")
    tree,           \* Seq of records [id, parent, kind, hasTools]
    leaf,           \* 0 (root) or 1..Len(tree)
    awaitingTool    \* BOOLEAN: last turn_end yielded status="awaiting_tool"

vars == <<state, runReq, mailbox, tree, leaf, awaitingTool>>

ActiveLeafHasTools ==
    leaf > 0 /\ tree[leaf].kind = "action" /\ tree[leaf].hasTools

NextID == Len(tree) + 1

Init ==
    /\ state = "Idle"
    /\ runReq = FALSE
    /\ mailbox = << >>
    /\ tree = << >>
    /\ leaf = 0
    /\ awaitingTool = FALSE

(* Helper: commit a sequence of entries chained from current leaf *)
RECURSIVE ChainEntries(_, _, _)
ChainEntries(baseTree, baseLeaf, seq) ==
    IF Len(seq) = 0 THEN baseTree
    ELSE
        LET newID == Len(baseTree) + 1
            entry == [id |-> newID, parent |-> baseLeaf, kind |-> Head(seq), hasTools |-> FALSE]
        IN ChainEntries(Append(baseTree, entry), newID, Tail(seq))

(* Verb 1a: append(user/compaction) while Idle (unconstrained host):
 * if awaitingTool, defers into FIFO mailbox instead of splitting tool_use -> tool_result. *)
AppendIdle(k) ==
    /\ state = "Idle"
    /\ k \in {"user", "compaction"}
    /\ IF awaitingTool THEN
           /\ Len(mailbox) < MaxMailbox
           /\ mailbox' = Append(mailbox, k)
           /\ UNCHANGED <<state, runReq, tree, leaf, awaitingTool>>
       ELSE
           /\ Len(tree) < MaxEntries
           /\ tree' = Append(tree, [id |-> NextID, parent |-> leaf, kind |-> k, hasTools |-> FALSE])
           /\ leaf' = NextID
           /\ UNCHANGED <<state, runReq, mailbox, awaitingTool>>

(* Verb 1b: append(source="tool") while Idle after awaiting_tool:
 * commits tool_result FIRST, then flushes any deferred mailbox entries AFTER it! *)
AppendToolResult ==
    /\ state = "Idle"
    /\ awaitingTool
    /\ Len(tree) + 1 + Len(mailbox) <= MaxEntries
    /\ LET toolEntry == [id |-> NextID, parent |-> leaf, kind |-> "tool", hasTools |-> FALSE]
           t1        == Append(tree, toolEntry)
           t2        == ChainEntries(t1, NextID, mailbox)
       IN /\ tree' = t2
          /\ leaf' = Len(t2)
    /\ mailbox' = << >>
    /\ awaitingTool' = FALSE
    /\ UNCHANGED <<state, runReq>>

(* Verb 1c: append(user/compaction) while Running -> always queued in Mailbox *)
AppendRunning(k) ==
    /\ state = "Running"
    /\ k \in {"user", "compaction"}
    /\ Len(mailbox) < MaxMailbox
    /\ mailbox' = Append(mailbox, k)
    /\ UNCHANGED <<state, runReq, tree, leaf, awaitingTool>>

(* Verb 2: run (idempotent) *)
RunIdle ==
    /\ state = "Idle"
    /\ ~awaitingTool
    /\ state' = "Running"
    /\ runReq' = FALSE
    /\ UNCHANGED <<mailbox, tree, leaf, awaitingTool>>

RunWhileRunning ==
    /\ state = "Running"
    /\ runReq' = TRUE
    /\ UNCHANGED <<state, mailbox, tree, leaf, awaitingTool>>

(* Step finishes with plain text action (no tool_use):
 * Barrier 1 drains mailbox, commits action, then Barrier 2 checks runReq. *)
StepCompleteText ==
    /\ state = "Running"
    /\ Len(tree) + Len(mailbox) + 1 <= MaxEntries
    /\ LET t1 == ChainEntries(tree, leaf, mailbox)
           l1 == IF Len(mailbox) = 0 THEN leaf ELSE Len(t1)
           actID == Len(t1) + 1
           t2 == Append(t1, [id |-> actID, parent |-> l1, kind |-> "action", hasTools |-> FALSE])
       IN /\ tree' = t2
          /\ leaf' = actID
          /\ mailbox' = << >>
          /\ IF runReq
             THEN /\ state' = "Running"
                  /\ runReq' = FALSE
             ELSE /\ state' = "Idle"
                  /\ runReq' = FALSE
          /\ awaitingTool' = FALSE

(* Step finishes with tool_use action (Effect Yield):
 * Barrier 1 drains pre-step mailbox, commits action(hasTools=TRUE),
 * DOES NOT drain post-step mailbox (preserved for AppendToolResult). *)
StepYieldToolUse ==
    /\ state = "Running"
    /\ Len(tree) + 1 <= MaxEntries
    /\ LET actID == NextID
       IN /\ tree' = Append(tree, [id |-> actID, parent |-> leaf, kind |-> "action", hasTools |-> TRUE])
          /\ leaf' = actID
          /\ state' = "Idle"
          /\ runReq' = FALSE
          /\ awaitingTool' = TRUE
          /\ UNCHANGED mailbox

(* Verb 3: abort while Running -> commits aborted action, drains mailbox, returns Idle *)
StepAbort ==
    /\ state = "Running"
    /\ Len(tree) + 1 + Len(mailbox) <= MaxEntries
    /\ LET actID == NextID
           t1    == Append(tree, [id |-> actID, parent |-> leaf, kind |-> "action", hasTools |-> FALSE])
           t2    == ChainEntries(t1, actID, mailbox)
       IN /\ tree' = t2
          /\ leaf' = Len(t2)
          /\ mailbox' = << >>
          /\ state' = "Idle"
          /\ runReq' = FALSE
          /\ awaitingTool' = FALSE

(* Verb 4: checkout while Idle -> moves active leaf losslessly *)
Checkout(target) ==
    /\ state = "Idle"
    /\ target \in 0..Len(tree)
    /\ leaf' = target
    /\ awaitingTool' = (target > 0 /\ tree[target].kind = "action" /\ tree[target].hasTools)
    /\ mailbox' = IF target = leaf THEN mailbox ELSE << >>
    /\ UNCHANGED <<state, runReq, tree>>

Next ==
    \/ \E k \in {"user", "compaction"} : AppendIdle(k)
    \/ AppendToolResult
    \/ \E k \in {"user", "compaction"} : AppendRunning(k)
    \/ RunIdle
    \/ RunWhileRunning
    \/ StepCompleteText
    \/ StepYieldToolUse
    \/ StepAbort
    \/ \E t \in 0..Len(tree) : Checkout(t)

Spec == Init /\ [][Next]_vars

(* ============================= INVARIANTS ============================= *)

TypeOK ==
    /\ state \in {"Idle", "Running"}
    /\ runReq \in BOOLEAN
    /\ awaitingTool \in BOOLEAN
    /\ leaf \in 0..Len(tree)

(* Invariant 1 (Wire Atomicity): No non-tool entry ever has an action(hasTools=TRUE)
 * as its direct parent when awaitingTool was resolved normally. *)
WireAtomicityInv ==
    \A i \in 1..Len(tree) :
        (tree[i].parent > 0 /\ tree[tree[i].parent].kind = "action" /\ tree[tree[i].parent].hasTools)
        => tree[i].kind = "tool"

(* Invariant 2 (Exact Pending Tools): Whenever awaitingTool is TRUE, the active leaf
 * MUST be an action(hasTools=TRUE) so crash-reopen ready.pending_tool_uses is exact. *)
PendingToolsExactInv ==
    awaitingTool => ActiveLeafHasTools

(* Invariant 3 (Quiescence & Zero-Drop): When Idle, runReq is FALSE, and mailbox
 * is non-empty ONLY when deferring observations across awaitingTool. *)
QuiescenceInv ==
    state = "Idle" => (~runReq /\ (Len(mailbox) > 0 => awaitingTool))

=============================================================================
