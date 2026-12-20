--------------------------- MODULE KernelMutants ---------------------------
(*
 * Mutant-injection suite for kernel.tla.
 *
 * Each non-"none" value of Bug plants a single deliberate defect in the
 * transition relation. TLC MUST find an invariant violation for every
 * mutant, proving that the invariants in kernel.tla are non-vacuous.
 *)
EXTENDS kernel

CONSTANT Bug

MutantAppendIdle(k, blobRef, cutID) ==
    /\ state = "Idle"
    /\ k \in {"user", "compaction"}
    /\ (Bug = "dangling_blob" \/ blobRef = 0 \/ blobRef \in blobs)
    /\ (Bug = "cross_branch_compaction" \/ cutID = 0 \/ cutID \in ActivePathIDs)
    /\ IF awaitingTool \/ (Bug = "mailbox_while_idle_no_tool" /\ ~awaitingTool) THEN
           /\ Len(mailbox) < MaxMailbox
           /\ mailbox' = Append(mailbox, k)
           /\ UNCHANGED <<state, runReq, branches, branchCount, records, nextRecID, blobs, headBranch, headRecord, awaitingTool>>
       ELSE
           /\ nextRecID <= MaxEntries
           /\ LET needNewBranch == (headRecord # 0)
                  tb == IF needNewBranch THEN branchCount + 1 ELSE headBranch
                  newMeta == IF headRecord <= 0 THEN [parentBranch |-> 0, parentRec |-> 0]
                             ELSE [parentBranch |-> headBranch, parentRec |-> headRecord]
                  fb == IF k = "compaction" THEN cutID ELSE 0
                  fk == IF k = "compaction" THEN cutID ELSE 0
                  rec == [id |-> nextRecID, kind |-> k, hasTools |-> FALSE, blob |-> blobRef, foldBefore |-> fb, firstKept |-> fk]
              IN /\ (needNewBranch => branchCount < MaxBranches)
                 /\ branchCount' = IF needNewBranch THEN branchCount + 1 ELSE branchCount
                 /\ branches' = IF needNewBranch THEN [branches EXCEPT ![tb] = newMeta] ELSE branches
                 /\ records' = [records EXCEPT ![tb] = Append(@, rec)]
                 /\ nextRecID' = nextRecID + 1
                 /\ headBranch' = tb
                 /\ headRecord' = 0
                 /\ UNCHANGED <<state, runReq, mailbox, blobs, awaitingTool>>

MutantCheckoutRoot ==
    /\ state = "Idle"
    /\ headBranch' = 1
    /\ headRecord' = -1
    /\ awaitingTool' = IF Bug = "stale_awaiting_tool" THEN awaitingTool ELSE FALSE
    /\ mailbox' = << >>
    /\ UNCHANGED <<state, runReq, branches, branchCount, records, nextRecID, blobs>>

MutantNext ==
    \/ \E b \in 1..MaxBlobs : PersistBlob(b)
    \/ \E k \in {"user", "compaction"} :
           \E b \in (IF Bug = "dangling_blob" THEN 0..MaxBlobs ELSE (blobs \cup {0})) :
               \E c \in (IF Bug = "cross_branch_compaction" THEN 0..MaxEntries ELSE (ActivePathIDs \cup {0})) :
                   MutantAppendIdle(k, b, c)
    \/ \E b \in (blobs \cup {0}) : AppendToolResult(b)
    \/ \E k \in {"user", "compaction"} : AppendRunning(k)
    \/ RunIdle
    \/ RunWhileRunning
    \/ StepCompleteText
    \/ StepYieldToolUse
    \/ StepAbort
    \/ MutantCheckoutRoot
    \/ \E rid \in 1..(nextRecID - 1) : CheckoutRecord(rid)
    \/ CrashAndReopen

MutantSpec == Init /\ [][MutantNext]_vars
=============================================================================
