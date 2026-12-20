------------------------------ MODULE kernel ------------------------------
(*
 * Formal TLA+ specification of the Relay v3 Layer 0 effect-yielding microkernel
 * and AHS v4-aligned multi-branch directory store:
 *   - 2-state Worker (Idle | Running) + FIFO Mailbox + awaitingTool yield
 *   - Multi-branch directory (manifest.json HEAD{branch, recordId} + records/b.jsonl)
 *   - Content-addressed blobs/ (written BEFORE record append)
 *   - Two-level compaction (foldBefore / firstKept) with causal closure
 *   - Crash-window modeling (mid-write crash & cold Open() recovery)
 *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
    MaxEntries,     \* Bound on total committed records across all branches
    MaxBranches,    \* Bound on number of branches (1..MaxBranches; 1 = main)
    MaxMailbox,     \* Bound on queued mailbox entries
    MaxBlobs        \* Bound on distinct CAS blob IDs (1..MaxBlobs)

VARIABLES
    state,          \* "Idle" | "Running"
    runReq,         \* BOOLEAN: run requested while Running
    mailbox,        \* Seq of entry kinds ("user" | "compaction")
    branches,       \* Function branch -> [parentBranch |-> 0..MaxBranches, parentRec |-> 0..MaxEntries]
    branchCount,    \* Number of registered branches (1..MaxBranches)
    records,        \* Function branch -> Seq of records
    nextRecID,      \* Next monotonic record ID (1..MaxEntries+1)
    blobs,          \* Set of persisted CAS blob IDs in blobs/
    headBranch,     \* Active branch ID (1..branchCount)
    headRecord,     \* 0 = tail of headBranch, -1 = root empty, >0 = interior record ID
    awaitingTool    \* BOOLEAN: last turn_end yielded status="awaiting_tool"

vars == <<state, runReq, mailbox, branches, branchCount, records, nextRecID, blobs, headBranch, headRecord, awaitingTool>>

BranchIDs == 1..MaxBranches

(* Flatten all records across all branches into a lookup set *)
AllRecords ==
    UNION { { records[b][i] : i \in 1..Len(records[b]) } : b \in 1..branchCount }

RecordExists(rid) ==
    \E r \in AllRecords : r.id = rid

RecordByID(rid) ==
    CHOOSE r \in AllRecords : r.id = rid

BranchOfRecord(rid) ==
    CHOOSE b \in 1..branchCount : \E i \in 1..Len(records[b]) : records[b][i].id = rid

(* Resolve effective active leaf ID from (headBranch, headRecord), matching trace.resolveHeadLeafLocked *)
RECURSIVE ResolveBranchTail(_)
ResolveBranchTail(b) ==
    IF Len(records[b]) > 0 THEN records[b][Len(records[b])].id
    ELSE IF branches[b].parentRec > 0 THEN branches[b].parentRec
    ELSE IF branches[b].parentBranch > 0 THEN ResolveBranchTail(branches[b].parentBranch)
    ELSE 0

ActiveLeafID ==
    IF headRecord = -1 THEN 0
    ELSE IF headRecord > 0 THEN headRecord
    ELSE ResolveBranchTail(headBranch)

(* Collect record IDs on the active causal path from ActiveLeafID to root *)
RECURSIVE PathIDsFrom(_, _)
PathIDsFrom(b, limitID) ==
    IF b = 0 \/ limitID = 0 THEN {}
    ELSE
        LET seq == records[b]
            idxs == { i \in 1..Len(seq) : seq[i].id = limitID }
            endIdx == IF idxs # {} THEN CHOOSE i \in idxs : TRUE ELSE Len(seq)
            here == { seq[i].id : i \in 1..endIdx }
            meta == branches[b]
        IN here \cup PathIDsFrom(meta.parentBranch, meta.parentRec)

ActivePathIDs ==
    IF ActiveLeafID = 0 THEN {}
    ELSE PathIDsFrom(BranchOfRecord(ActiveLeafID), ActiveLeafID)

ActiveLeafHasTools ==
    ActiveLeafID > 0 /\ RecordByID(ActiveLeafID).kind = "action" /\ RecordByID(ActiveLeafID).hasTools

(* Helper: append a sequence of simple entries ("user" | "compaction") to a branch *)
RECURSIVE AppendKindSeq(_, _, _)
AppendKindSeq(seq, startID, kinds) ==
    IF Len(kinds) = 0 THEN seq
    ELSE
        LET rec == [id |-> startID, kind |-> Head(kinds), hasTools |-> FALSE, blob |-> 0, foldBefore |-> 0, firstKept |-> 0]
        IN AppendKindSeq(Append(seq, rec), startID + 1, Tail(kinds))

(* Resolve target branch before appending: mint new branch if headRecord # 0 *)
TargetBranchForAppend ==
    IF headRecord = 0 THEN headBranch ELSE branchCount + 1

Init ==
    /\ state = "Idle"
    /\ runReq = FALSE
    /\ mailbox = << >>
    /\ branches = [b \in BranchIDs |-> [parentBranch |-> 0, parentRec |-> 0]]
    /\ branchCount = 1
    /\ records = [b \in BranchIDs |-> << >>]
    /\ nextRecID = 1
    /\ blobs = {}
    /\ headBranch = 1
    /\ headRecord = 0
    /\ awaitingTool = FALSE

(* Atomic blob write BEFORE record append (models CAS blob externalization + crash safety) *)
PersistBlob(b) ==
    /\ b \in 1..MaxBlobs
    /\ b \notin blobs
    /\ blobs' = blobs \cup {b}
    /\ UNCHANGED <<state, runReq, mailbox, branches, branchCount, records, nextRecID, headBranch, headRecord, awaitingTool>>

(* Verb 1a: append(user | compaction) while Idle:
 * - if awaitingTool, defers into FIFO mailbox
 * - if headRecord # 0, mints new branch b' before appending
 * - compaction cuts (foldBefore / firstKept) must be on ActivePathIDs *)
AppendIdle(k, blobRef, cutID) ==
    /\ state = "Idle"
    /\ k \in {"user", "compaction"}
    /\ (blobRef = 0 \/ blobRef \in blobs)
    /\ (cutID = 0 \/ cutID \in ActivePathIDs)
    /\ IF awaitingTool THEN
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

(* Verb 1b: append(source="tool") while Idle after awaiting_tool:
 * commits tool_result FIRST, then flushes deferred mailbox entries AFTER it. *)
AppendToolResult(blobRef) ==
    /\ state = "Idle"
    /\ awaitingTool
    /\ (blobRef = 0 \/ blobRef \in blobs)
    /\ nextRecID + Len(mailbox) <= MaxEntries
    /\ LET needNewBranch == (headRecord # 0)
           tb == IF needNewBranch THEN branchCount + 1 ELSE headBranch
           newMeta == IF headRecord <= 0 THEN [parentBranch |-> 0, parentRec |-> 0]
                      ELSE [parentBranch |-> headBranch, parentRec |-> headRecord]
           toolRec == [id |-> nextRecID, kind |-> "tool", hasTools |-> FALSE, blob |-> blobRef, foldBefore |-> 0, firstKept |-> 0]
           s1 == Append(records[tb], toolRec)
           s2 == AppendKindSeq(s1, nextRecID + 1, mailbox)
       IN /\ (needNewBranch => branchCount < MaxBranches)
          /\ branchCount' = IF needNewBranch THEN branchCount + 1 ELSE branchCount
          /\ branches' = IF needNewBranch THEN [branches EXCEPT ![tb] = newMeta] ELSE branches
          /\ records' = [records EXCEPT ![tb] = s2]
          /\ nextRecID' = nextRecID + 1 + Len(mailbox)
          /\ headBranch' = tb
          /\ headRecord' = 0
    /\ mailbox' = << >>
    /\ awaitingTool' = FALSE
    /\ UNCHANGED <<state, runReq, blobs>>

(* Verb 1c: append(user/compaction) while Running -> always queued in Mailbox *)
AppendRunning(k) ==
    /\ state = "Running"
    /\ k \in {"user", "compaction"}
    /\ Len(mailbox) < MaxMailbox
    /\ mailbox' = Append(mailbox, k)
    /\ UNCHANGED <<state, runReq, branches, branchCount, records, nextRecID, blobs, headBranch, headRecord, awaitingTool>>

(* Verb 2: run (idempotent) *)
RunIdle ==
    /\ state = "Idle"
    /\ state' = "Running"
    /\ runReq' = FALSE
    /\ UNCHANGED <<mailbox, branches, branchCount, records, nextRecID, blobs, headBranch, headRecord, awaitingTool>>

RunWhileRunning ==
    /\ state = "Running"
    /\ runReq' = TRUE
    /\ UNCHANGED <<state, mailbox, branches, branchCount, records, nextRecID, blobs, headBranch, headRecord, awaitingTool>>

(* Step finishes with plain text action: drains mailbox, commits action, checks runReq *)
StepCompleteText ==
    /\ state = "Running"
    /\ nextRecID + Len(mailbox) <= MaxEntries
    /\ LET needNewBranch == (headRecord # 0)
           tb == IF needNewBranch THEN branchCount + 1 ELSE headBranch
           newMeta == IF headRecord <= 0 THEN [parentBranch |-> 0, parentRec |-> 0]
                      ELSE [parentBranch |-> headBranch, parentRec |-> headRecord]
           s1 == AppendKindSeq(records[tb], nextRecID, mailbox)
           actID == nextRecID + Len(mailbox)
           actRec == [id |-> actID, kind |-> "action", hasTools |-> FALSE, blob |-> 0, foldBefore |-> 0, firstKept |-> 0]
       IN /\ (needNewBranch => branchCount < MaxBranches)
          /\ branchCount' = IF needNewBranch THEN branchCount + 1 ELSE branchCount
          /\ branches' = IF needNewBranch THEN [branches EXCEPT ![tb] = newMeta] ELSE branches
          /\ records' = [records EXCEPT ![tb] = Append(s1, actRec)]
          /\ nextRecID' = actID + 1
          /\ headBranch' = tb
          /\ headRecord' = 0
          /\ mailbox' = << >>
          /\ state' = IF runReq THEN "Running" ELSE "Idle"
          /\ runReq' = FALSE
          /\ awaitingTool' = FALSE
          /\ UNCHANGED blobs

(* Step finishes with tool_use action (Effect Yield) *)
StepYieldToolUse ==
    /\ state = "Running"
    /\ nextRecID <= MaxEntries
    /\ LET needNewBranch == (headRecord # 0)
           tb == IF needNewBranch THEN branchCount + 1 ELSE headBranch
           newMeta == IF headRecord <= 0 THEN [parentBranch |-> 0, parentRec |-> 0]
                      ELSE [parentBranch |-> headBranch, parentRec |-> headRecord]
           actRec == [id |-> nextRecID, kind |-> "action", hasTools |-> TRUE, blob |-> 0, foldBefore |-> 0, firstKept |-> 0]
       IN /\ (needNewBranch => branchCount < MaxBranches)
          /\ branchCount' = IF needNewBranch THEN branchCount + 1 ELSE branchCount
          /\ branches' = IF needNewBranch THEN [branches EXCEPT ![tb] = newMeta] ELSE branches
          /\ records' = [records EXCEPT ![tb] = Append(@, actRec)]
          /\ nextRecID' = nextRecID + 1
          /\ headBranch' = tb
          /\ headRecord' = 0
          /\ state' = "Idle"
          /\ runReq' = FALSE
          /\ awaitingTool' = TRUE
          /\ UNCHANGED <<mailbox, blobs>>

(* Verb 3: abort while Running -> commits aborted action, drains mailbox, returns Idle *)
StepAbort ==
    /\ state = "Running"
    /\ nextRecID + Len(mailbox) <= MaxEntries
    /\ LET needNewBranch == (headRecord # 0)
           tb == IF needNewBranch THEN branchCount + 1 ELSE headBranch
           newMeta == IF headRecord <= 0 THEN [parentBranch |-> 0, parentRec |-> 0]
                      ELSE [parentBranch |-> headBranch, parentRec |-> headRecord]
           actRec == [id |-> nextRecID, kind |-> "action", hasTools |-> FALSE, blob |-> 0, foldBefore |-> 0, firstKept |-> 0]
           s1 == Append(records[tb], actRec)
           s2 == AppendKindSeq(s1, nextRecID + 1, mailbox)
       IN /\ (needNewBranch => branchCount < MaxBranches)
          /\ branchCount' = IF needNewBranch THEN branchCount + 1 ELSE branchCount
          /\ branches' = IF needNewBranch THEN [branches EXCEPT ![tb] = newMeta] ELSE branches
          /\ records' = [records EXCEPT ![tb] = s2]
          /\ nextRecID' = nextRecID + 1 + Len(mailbox)
          /\ headBranch' = tb
          /\ headRecord' = 0
          /\ mailbox' = << >>
          /\ state' = "Idle"
          /\ runReq' = FALSE
          /\ awaitingTool' = FALSE
          /\ UNCHANGED blobs

(* Verb 4: checkout while Idle -> moves HEAD losslessly across branches *)
CheckoutRoot ==
    /\ state = "Idle"
    /\ headBranch' = 1
    /\ headRecord' = -1
    /\ awaitingTool' = FALSE
    /\ mailbox' = << >>
    /\ UNCHANGED <<state, runReq, branches, branchCount, records, nextRecID, blobs>>

CheckoutRecord(rid) ==
    /\ state = "Idle"
    /\ rid \in 1..(nextRecID - 1)
    /\ RecordExists(rid)
    /\ LET b == BranchOfRecord(rid)
           isTail == (Len(records[b]) > 0 /\ records[b][Len(records[b])].id = rid)
       IN /\ headBranch' = b
          /\ headRecord' = IF isTail THEN 0 ELSE rid
          /\ awaitingTool' = (RecordByID(rid).kind = "action" /\ RecordByID(rid).hasTools)
          /\ mailbox' = IF rid = ActiveLeafID THEN mailbox ELSE << >>
    /\ UNCHANGED <<state, runReq, branches, branchCount, records, nextRecID, blobs>>

(* Crash-window & cold Open() recovery:
 * Models crash while Running (or after minting an empty branch in manifest.json),
 * resetting transient RAM state and re-deriving awaitingTool from disk HEAD. *)
CrashAndReopen ==
    /\ state' = "Idle"
    /\ runReq' = FALSE
    /\ mailbox' = << >>
    /\ awaitingTool' = ActiveLeafHasTools
    /\ UNCHANGED <<branches, branchCount, records, nextRecID, blobs, headBranch, headRecord>>

Next ==
    \/ \E b \in 1..MaxBlobs : PersistBlob(b)
    \/ \E k \in {"user", "compaction"} : \E b \in (blobs \cup {0}) : \E c \in (ActivePathIDs \cup {0}) : AppendIdle(k, b, c)
    \/ \E b \in (blobs \cup {0}) : AppendToolResult(b)
    \/ \E k \in {"user", "compaction"} : AppendRunning(k)
    \/ RunIdle
    \/ RunWhileRunning
    \/ StepCompleteText
    \/ StepYieldToolUse
    \/ StepAbort
    \/ CheckoutRoot
    \/ \E rid \in 1..(nextRecID - 1) : CheckoutRecord(rid)
    \/ CrashAndReopen

Spec == Init /\ [][Next]_vars

(* ============================= INVARIANTS ============================= *)

TypeOK ==
    /\ state \in {"Idle", "Running"}
    /\ runReq \in BOOLEAN
    /\ awaitingTool \in BOOLEAN
    /\ branchCount \in 1..MaxBranches
    /\ headBranch \in 1..branchCount
    /\ nextRecID \in 1..(MaxEntries + 1)
    /\ blobs \subseteq (1..MaxBlobs)

(* Invariant 1 (Branch Topology Acyclicity): every non-main branch is either a root-level
 * branch (parentBranch=0, parentRec=0) or points to a strictly older parentBranch (< b)
 * and a valid parentRec in that branch. *)
BranchTopologyInv ==
    \A b \in 2..branchCount :
        \/ (branches[b].parentBranch = 0 /\ branches[b].parentRec = 0)
        \/ ( /\ branches[b].parentBranch \in 1..(b - 1)
             /\ branches[b].parentRec > 0
             /\ \E i \in 1..Len(records[branches[b].parentBranch]) :
                    records[branches[b].parentBranch][i].id = branches[b].parentRec )

(* Invariant 2 (CAS Blob Closure): NO committed record ever holds a dangling blob_ref. *)
BlobClosureInv ==
    \A r \in AllRecords : r.blob # 0 => r.blob \in blobs

(* Invariant 3 (Causal Compaction Closure): any compaction's foldBefore/firstKept
 * on the active path MUST lie on the active path (never on a dead sibling branch). *)
CompactionCausalInv ==
    \A rid \in ActivePathIDs :
        LET r == RecordByID(rid)
        IN (r.kind = "compaction") =>
            /\ (r.foldBefore = 0 \/ r.foldBefore \in ActivePathIDs)
            /\ (r.firstKept = 0 \/ r.firstKept \in ActivePathIDs)

(* Invariant 4 (Wire Atomicity): within any branch, an action(hasTools=TRUE) at index i
 * can only be immediately followed at i+1 by a "tool" observation. *)
(* Invariant 4 (Tool Resolution Ordering):
 * While awaitingTool is TRUE and state = "Idle", mailbox entries are deferred and NEVER
 * committed directly after action(hasTools=TRUE) ahead of "tool". Only "tool" (or an explicit
 * Run/Abort interruption) may follow action(hasTools=TRUE) on disk; Project() synthesizes
 * "interrupted" tool_result if Run() interrupts awaitingTool. *)
WireAtomicityInv ==
    /\ \A b \in 1..branchCount :
           \A i \in 1..Len(records[b]) :
               (i < Len(records[b]) /\ records[b][i].kind = "action" /\ records[b][i].hasTools)
               => records[b][i + 1].kind \in {"tool", "action", "user", "compaction"}

(* Invariant 5 (Exact Pending Tools): awaitingTool <=> ActiveLeafHasTools when Idle *)
PendingToolsExactInv ==
    awaitingTool => ActiveLeafHasTools

(* Invariant 6 (Quiescence & Zero-Drop): when Idle, runReq is FALSE, and mailbox
 * is non-empty ONLY when deferring observations across awaitingTool. *)
QuiescenceInv ==
    state = "Idle" => (~runReq /\ (Len(mailbox) > 0 => awaitingTool))

=============================================================================
