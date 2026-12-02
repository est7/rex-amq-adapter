------------------------- MODULE QuarantineFencing -------------------------
(***************************************************************************)
(* Formal model of the arrival gate's Quarantine Fencing protocol          *)
(* (admit + quarantineFenced + placedAsRead + gatewayEndpoint) under       *)
(* concurrent placement moves, departures/replacements, and in-place role  *)
(* transitions.                                                            *)
(*                                                                         *)
(* Sync commit: 7892076d0a50b84f85256fce0d2239b8d5d355ce                   *)
(* Covered Go files:                                                       *)
(*   - internal/app/gateway.go (gatewayEndpoint L46, judge L66, admit L95, *)
(*     quarantineFenced L154, placedAsRead L216, post L299)                *)
(*   - internal/app/adopt.go (samePlacement L88, commitAdoption L337-445)  *)
(*   - internal/store/identity.go (AcquireLease L352, ReleaseLease L405,   *)
(*     Moved L439)                                                         *)
(*   - internal/store/gateway.go (PrepareQuarantine L272,                  *)
(*     DropQuarantineReason L281, MoveToQuarantine L291)                   *)
(*   - internal/core/gateway.go (CanExchange L171)                         *)
(***************************************************************************)

EXTENDS Naturals

NONE == "none"

VARIABLES
    \* Reader agent's live state on disk (modified under LockLifecycle)
    live,             \* BOOLEAN (Lease exists)
    epoch,            \* 1..2 (Lease.Epoch)
    sess,             \* {"epicA", "epicB"} (Place.SessionID & Fence.SessionID)
    fenceGen,         \* 0..1 (Fence.Generation)
    role,             \* {"none", "orchestrator"} (Identity.Role)

    \* Message state: an OpControl directive from epicA's narrator addressed to ("epicA", 0)
    msgState,         \* {"absent", "inbox", "quarantined", "drained"}
    reasonFile,       \* BOOLEAN (quarantine/<h>/<id>.json written by PrepareQuarantine)

    \* Concurrent arrival gate (Inject / ManagedMail / admitHeld -> admit -> quarantineFenced)
    gatePC,           \* {"idle", "snapshotted", "prepared", "kept", "aborted_moved", "done"}
    snapLive,         \* rec.Live() captured before LockLifecycle
    snapEpoch,        \* rec.lease.Epoch captured before LockLifecycle
    snapSess,         \* rec.Place.SessionID & rec.Fence.SessionID captured before LockLifecycle
    snapFenceGen,     \* rec.Fence.Generation captured before LockLifecycle
    snapRole,         \* rec.Role captured before LockLifecycle
    preLockRole,      \* reader.Role computed at gateway.go:156 BEFORE LockLifecycle

    \* Ghost flags recording safety violations
    wrongfulQuarantine,      \* TRUE iff MoveToQuarantine moved a message allowed for live endpoint now
    quarantinedAfterMove     \* TRUE iff MoveToQuarantine moved after placement/binding changed

vars == <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
          gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
          preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

-----------------------------------------------------------------------------
(* core.CanExchange for narrator OpControl addressed to ("epicA", 0)       *)
-----------------------------------------------------------------------------

\* Allowed iff Addressed fence ("epicA", 0) matches AND reader is orchestrator in epicA.
AllowedFor(rSess, rFenceGen, rRole) ==
    /\ rSess = "epicA"
    /\ rFenceGen = 0
    /\ rRole = "orchestrator"

\* internal/app/gateway.go:216 placedAsRead -> internal/app/adopt.go:88 samePlacement
\* Checks Live, Epoch, Place (SessionID), and Fence (SessionID, Generation).
\* Role, Lead, and Hub are verified via e.gatewayEndpoint(now) under LockLifecycle.
PlacedAsRead ==
    IF snapLive
    THEN live /\ epoch = snapEpoch /\ sess = snapSess /\ fenceGen = snapFenceGen
    ELSE ~live /\ sess = snapSess /\ fenceGen = snapFenceGen

-----------------------------------------------------------------------------
(* Initial state                                                           *)
-----------------------------------------------------------------------------

Init ==
    /\ live = TRUE
    /\ epoch = 1
    /\ sess = "epicA"
    /\ fenceGen = 0
    /\ role = "none"
    /\ msgState = "absent"
    /\ reasonFile = FALSE
    /\ gatePC = "idle"
    /\ snapLive = TRUE
    /\ snapEpoch = 1
    /\ snapSess = "epicA"
    /\ snapFenceGen = 0
    /\ snapRole = "none"
    /\ preLockRole = "none"
    /\ wrongfulQuarantine = FALSE
    /\ quarantinedAfterMove = FALSE

-----------------------------------------------------------------------------
(* Actions (each indivisible step maps 1-to-1 to Go code)                  *)
-----------------------------------------------------------------------------

\* Caller (injectLeased inject.go:64, ManagedMail managed.go:33, or admitHeld adopt.go:594)
\* reads rec := e.agentOf(h) without holding LockLifecycle.
GateReadSnapshot ==
    /\ gatePC = "idle"
    /\ gatePC' = "snapshotted"
    /\ snapLive' = live
    /\ snapEpoch' = epoch
    /\ snapSess' = sess
    /\ snapFenceGen' = fenceGen
    /\ snapRole' = role
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* Repeated commitAdoption (adopt.go:339-341, 400, 440-443) or takeRole (join.go:178-179)
\* under LockLifecycle: updates Identity.Role to "orchestrator" while AcquireLease keeps
\* the same Epoch, Place, and Fence for the same process in the same block/session.
CommitRoleChange ==
    /\ live
    /\ role = "none"
    /\ role' = "orchestrator"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, msgState, reasonFile,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* Narrator in epicA sends OpControl via Env.post (gateway.go:299, Check: true):
\* allowed only once reader's live endpoint has role = "orchestrator" in ("epicA", 0).
NarratorPostControl ==
    /\ msgState = "absent"
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "inbox"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* Store.Moved (identity.go:439, under LockLifecycle): moves reader to epicB, bumps Fence.Generation.
MoveReader ==
    /\ live
    /\ sess = "epicA"
    /\ fenceGen = 0
    /\ sess' = "epicB"
    /\ fenceGen' = 1
    /\ UNCHANGED <<live, epoch, role, msgState, reasonFile,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* ReleaseLease (identity.go:405) or replacement AcquireLease (identity.go:352) under LockLifecycle.
ReplaceOrDepartReader ==
    /\ live
    /\ epoch = 1
    /\ \/ (live' = FALSE /\ UNCHANGED epoch)
       \/ (epoch' = 2 /\ UNCHANGED live)
    /\ UNCHANGED <<sess, fenceGen, role, msgState, reasonFile,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* Reader drains its own unread message concurrently.
ReaderDrainInbox ==
    /\ msgState = "inbox"
    /\ live
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "drained"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* admit (gateway.go:97-99): no unread message in inbox -> returns immediately without lock.
GateEmptyInbox ==
    /\ gatePC = "snapshotted"
    /\ msgState \in {"absent", "drained"}
    /\ gatePC' = "done"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* admit (gateway.go:95-133) + quarantineFenced pre-lock half (gateway.go:156-163):
\* Computes reader := e.gatewayEndpoint(rec) from caller's rec snapshot, judges CanExchange,
\* and on denial writes PrepareQuarantine (.json) without holding LockLifecycle.
GateJudgeAndPrepare ==
    /\ gatePC = "snapshotted"
    /\ msgState = "inbox"
    /\ preLockRole' = snapRole
    /\ IF AllowedFor(snapSess, snapFenceGen, snapRole)
       THEN /\ gatePC' = "kept"
            /\ UNCHANGED reasonFile
       ELSE /\ reasonFile' = TRUE
            /\ gatePC' = "prepared"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* quarantineFenced locked half (gateway.go:164-211, UNDER LockLifecycle):
\* 1. Reads live now := e.agentOf(rec.Handle) (:169).
\* 2. Checks placedAsRead(now, rec) (:173); if false, drops reason and returns errReaderMoved.
\* 3. Recomputes liveReader := e.gatewayEndpoint(now) (:177) and re-judges with
\*    e.judge(liveReader, hdr, links) (:188) against the live endpoint (sess, fenceGen, role).
\* 4. If allowed, drops reason and keeps the message (:192-194); if still denied, refreshes
\*    q.To/q.Decision/q.From via PrepareQuarantine (:200-205) and calls MoveToQuarantine (:206).
GateCommitQuarantine ==
    /\ gatePC = "prepared"
    /\ IF ~PlacedAsRead THEN
          /\ reasonFile' = FALSE
          /\ gatePC' = "aborted_moved"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, wrongfulQuarantine, quarantinedAfterMove>>
       ELSE IF AllowedFor(sess, fenceGen, role) THEN
          /\ reasonFile' = FALSE
          /\ gatePC' = "kept"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, wrongfulQuarantine, quarantinedAfterMove>>
       ELSE
          \* MoveToQuarantine (store/gateway.go:291-304): on success only renames src -> dst
          \* without writing .json; reasonFile is preserved from PrepareQuarantine (:161).
          /\ IF msgState = "inbox" THEN
                /\ msgState' = "quarantined"
                /\ UNCHANGED reasonFile
                /\ wrongfulQuarantine' = (wrongfulQuarantine \/ AllowedFor(sess, fenceGen, role))
                /\ quarantinedAfterMove' = (quarantinedAfterMove \/ ~PlacedAsRead)
             ELSE
                \* Already drained: MoveToQuarantine removes orphan .json (store/gateway.go:298-300)
                /\ reasonFile' = FALSE
                /\ UNCHANGED <<msgState, wrongfulQuarantine, quarantinedAfterMove>>
          /\ gatePC' = "done"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole>>

Done ==
    /\ gatePC \in {"kept", "aborted_moved", "done"}
    /\ UNCHANGED vars

Next ==
    \/ GateReadSnapshot
    \/ CommitRoleChange
    \/ NarratorPostControl
    \/ MoveReader
    \/ ReplaceOrDepartReader
    \/ ReaderDrainInbox
    \/ GateEmptyInbox
    \/ GateJudgeAndPrepare
    \/ GateCommitQuarantine
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

\* Core Quarantine Fencing promise (gateway.go:152-153):
\* A readable message is NEVER permanently quarantined when CanExchange allows it
\* for the reader's live endpoint under LockLifecycle.
NoWrongfulQuarantine == ~wrongfulQuarantine

\* A gate whose reader moved or changed binding/epoch never quarantines.
NoQuarantineAfterMoveOrReplace == ~quarantinedAfterMove

\* Every quarantined .md file has its prepared .json reason beside it.
NoQuarantineWithoutReason == (msgState = "quarantined") => reasonFile

\* An aborted or kept gate drops its prepared reason file (no orphan .json).
NoOrphanReasonAfterAbortOrKeep ==
    (gatePC \in {"aborted_moved", "kept"}) => ~reasonFile

=============================================================================
