---------------------------- MODULE KernelTrace ----------------------------
(*
 * Trace validation harness for kernel.tla.
 *
 * Consumes a concrete Trace sequence emitted by real Go execution of
 * pkg/relay + ext/store (supplied via TraceData.tla) and verifies with TLC
 * that:
 *   1. Every observed step is a legal transition of kernel.tla's Next relation.
 *   2. Every observed abstract state matches the spec's derived state.
 *   3. Every kernel.tla invariant holds at every step.
 *   4. The entire trace is consumed to completion (TraceReachedEnd).
 *)
EXTENDS kernel, TraceData

VARIABLE pc

traceVars == <<vars, pc>>

MatchesRow(row) ==
    /\ state = row.state
    /\ awaitingTool = row.awaitingTool
    /\ branchCount = row.branchCount
    /\ headBranch = row.headBranch
    /\ headRecord = row.headRecord
    /\ ActiveLeafID = row.activeLeaf
    /\ nextRecID = row.nextRecID
    /\ Len(mailbox) = row.mailboxLen

MatchesNextRow(row) ==
    /\ state' = row.state
    /\ awaitingTool' = row.awaitingTool
    /\ branchCount' = row.branchCount
    /\ headBranch' = row.headBranch
    /\ headRecord' = row.headRecord
    /\ ActiveLeafID' = row.activeLeaf
    /\ nextRecID' = row.nextRecID
    /\ Len(mailbox') = row.mailboxLen

ActionAllowed(act) ==
    \/ (act = "AppendIdle" /\ \E k \in {"user", "compaction"} : \E b \in (blobs \cup {0}) : \E c \in (ActivePathIDs \cup {0}) : AppendIdle(k, b, c))
    \/ (act = "AppendToolResult" /\ \E b \in (blobs \cup {0}) : AppendToolResult(b))
    \/ (act = "AppendRunning" /\ \E k \in {"user", "compaction"} : AppendRunning(k))
    \/ (act = "RunIdle" /\ RunIdle)
    \/ (act = "RunWhileRunning" /\ RunWhileRunning)
    \/ (act = "StepCompleteText" /\ StepCompleteText)
    \/ (act = "StepYieldToolUse" /\ StepYieldToolUse)
    \/ (act = "StepAbort" /\ StepAbort)
    \/ (act = "CheckoutRoot" /\ CheckoutRoot)
    \/ (act = "CheckoutRecord" /\ \E rid \in 1..(nextRecID - 1) : CheckoutRecord(rid))
    \/ (act = "CrashAndReopen" /\ CrashAndReopen)

TraceInit ==
    /\ Init
    /\ pc = 1
    /\ MatchesRow(Trace[1])

TraceStep ==
    /\ pc < Len(Trace)
    /\ LET nextRow == Trace[pc + 1]
       IN /\ ActionAllowed(nextRow.action)
          /\ MatchesNextRow(nextRow)
    /\ pc' = pc + 1

TraceDone ==
    /\ pc = Len(Trace)
    /\ UNCHANGED traceVars

TraceNext == TraceStep \/ TraceDone

TraceSpec == TraceInit /\ [][TraceNext]_traceVars /\ WF_traceVars(TraceStep)

TraceReachedEnd == <>(pc = Len(Trace))
=============================================================================
