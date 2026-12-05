---------------------------- MODULE AdoptLease ----------------------------
(***************************************************************************)
(* Formal model of Identity/Lease invariants (I1-I4) and 3-phase Adopt     *)
(* (Probe / Commit / Reconcile) in rex-amq-adapter.                        *)
(*                                                                         *)
(* Sync commit: f50fa2ed428eecf251419fe2f0f6faead47860fc                   *)
(* ForgetIdentity (two-step forget) re-synced at:                          *)
(*   968c75b03e0ef960bd4e73164ab018b16716c952                              *)
(* Covered Go files:                                                       *)
(*   - internal/store/identity.go (PutIdentity, AcquireLease,              *)
(*     FinishAdoption, ReleaseLease, Moved, ForgetIdentity, Fence.moved)   *)
(*   - internal/app/adopt.go (Adopt, samePlacement, liveIn, probeAdoption, *)
(*     commitAdoption, reconcileAdoption, labelPane, stillCommitted,       *)
(*     admitHeld, finishAdoption)                                          *)
(*   - internal/app/incumbent.go (resolveIdentity, heldElsewhere,          *)
(*     holderGone)                                                         *)
(*   - internal/app/lifecycle.go (releaseBound, sameBinding, sameLease)    *)
(*   - internal/app/discovery.go (followMoves)                             *)
(*                                                                         *)
(* Concurrency fidelity note on labelPane (adopt.go:31-33,494,552-568):    *)
(*   labelPane holds LockPane(block) (not LockLifecycle), checks           *)
(*   sameBinding(now, c.rec) at :564, and then calls Rex.RenameBlock at    *)
(*   :567 while still holding LockPane. Two Go realities are modeled:      *)
(*   1. A competing commitAdoption holds LockLifecycle (:266) and can      *)
(*      replace the lease while RenameBlock is in flight, so the old       *)
(*      RenameBlock CAN finish writing late; LockPane serializes the       *)
(*      replacement's labelPane after it to restore the pane label         *)
(*      (lockfree_race_test.go:577-623), and finishAdoption (:622) still   *)
(*      returns errSuperseded.                                             *)
(*   2. Rex.RenameBlock errors (Adoption.LabelErr) are nonfatal by design  *)
(*      (adopt.go:31-33,494,552): adoption still proceeds through          *)
(*      finishAdoption with the previous handle displayed until a later    *)
(*      rename succeeds. ReconcileLabelDone (success) and                  *)
(*      ReconcileLabelFail (nonfatal LabelErr) model both outcomes, so     *)
(*      PaneLabelMatchesLiveAdopted asserts convergence whenever the live  *)
(*      replacement's RenameBlock succeeded (labelOK), while               *)
(*      SupersededNeverStartsLabelWrite, SupersededNeverFinishesAdoption,  *)
(*      and LockPane release hold unconditionally.                         *)
(*                                                                         *)
(* Ghost-lease reaping model scope (adopt.go: probeAdoption,               *)
(* admitWithGhostReap, ghostReason, sameGhost):                            *)
(*   Models post-read server-instance checks (ServerRestarts: 1 -> 2),     *)
(*   SamePlacement/SameGhost fencing (including srvInst), and both reaping *)
(*   a dead/pre-restart ghost and committing without reaping (non-blocking *)
(*   or uncontested). Refused-admission zero-mutation checks, full         *)
(*   contestedStandings, evaluateAdmission trial-vs-original diff, and     *)
(*   observeBinding's positively-bound local foreground override are       *)
(*   verified by Go -race tests in internal/app/ghost_lease_refusal_test.go.*)
(***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS
    Handles,      \* e.g. {"h1", "h2"} (same harness kind, testing I1/I3/I4)
    Blocks,       \* e.g. {"b1", "b2"} (blocks on one Rex server)
    Sessions,     \* e.g. {"s1", "s2"} (Rex sessions for Fence / Moved)
    Convs,        \* e.g. {"c1", "c2"} (agent conversation IDs for I1 / /clear)
    Procs,        \* e.g. {"p1", "p2"} (OS process incarnations)
    MaxEpoch,     \* e.g. 3
    MaxGen,       \* e.g. 2
    MaxAttempts   \* e.g. 3 (matches adoptProbes = 3 in adopt.go:71)

NONE == "none"

Adopters == {"a1", "a2"}

VARIABLES
    identities,           \* [Handles -> [exists, sessions, currentConv, fenceSess, fenceGen, lastEpoch]]
    leases,               \* [Handles -> [live, block, sess, proc, epoch, srvInst, adopting, labelOK]]
    procAlive,            \* [Procs -> BOOLEAN]
    serverInst,           \* 1..2 (Rex server instance; increments once on ServerRestarts)
    blockSess,            \* [Blocks -> Sessions] (ground-truth Rex session of each block)
    paneLock,             \* [Blocks -> Adopters \cup {NONE}] (e.Store.LockPane at adopt.go:555)
    paneLabel,            \* [Blocks -> Handles \cup {NONE}]
    adopter,              \* [Adopters -> adopter state]
    departSnap,           \* [active, handle, block, proc, epoch, conv] (in-flight SessionEnd / Depart)
    departsDone,          \* 0..1 bound on Depart snapshots
    movesDone,            \* 0..1 bound on Store.Moved
    badRelease,           \* Ghost: TRUE if stale-epoch ReleaseLease or mismatched releaseBound succeeded
    stoleLiveInc,         \* Ghost: TRUE if Commit stole a live provably-alive incumbent in another block
    staleEvict,           \* Ghost: TRUE if Commit evicted a newer occupant not matching probe
    reapedLiveGhost,      \* Ghost: TRUE if Commit reaped a live ghost on the current Rex server instance
    supersededLabelStart, \* Ghost: TRUE if labelPane started RenameBlock when !sameBinding at adopt.go:564
    supersededFinish,     \* Ghost: TRUE if finishAdoption completed when !sameBinding at adopt.go:622
    staleFinish,          \* Ghost: TRUE if finishAdoption completed after Place/Fence moved
    occupant              \* [Handles -> BOOLEAN]: the occupant left state named for h (window notes,
                          \* activity recency, ledger, inject log, titles, turn) that ForgetIdentity removes

vars == <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
          departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
          supersededLabelStart, supersededFinish, staleFinish, occupant>>

-----------------------------------------------------------------------------
(* Snapshot & matching helpers mirroring Go predicates                     *)
-----------------------------------------------------------------------------

NoSnap == [present |-> FALSE, handle |-> NONE, block |-> NONE, sess |-> NONE,
           proc |-> NONE, epoch |-> 0, srvInst |-> 0, conv |-> NONE, fenceSess |-> NONE, fenceGen |-> 0]

SnapOf(h) ==
    [present   |-> TRUE,
     handle    |-> h,
     block     |-> leases[h].block,
     sess      |-> leases[h].sess,
     proc      |-> leases[h].proc,
     epoch     |-> leases[h].epoch,
     srvInst   |-> leases[h].srvInst,
     conv      |-> identities[h].currentConv,
     fenceSess |-> identities[h].fenceSess,
     fenceGen  |-> identities[h].fenceGen]

\* internal/app/lifecycle.go:227 sameBinding + sameLease
SameBinding(h, snap) ==
    /\ snap.present
    /\ h = snap.handle
    /\ leases[h].live
    /\ leases[h].epoch = snap.epoch
    /\ leases[h].block = snap.block
    /\ leases[h].proc = snap.proc
    /\ identities[h].currentConv = snap.conv

\* internal/app/adopt.go:88 samePlacement (includes ServerInstance)
SamePlacement(h, snap) ==
    /\ SameBinding(h, snap)
    /\ leases[h].sess = snap.sess
    /\ leases[h].srvInst = snap.srvInst
    /\ identities[h].fenceSess = snap.fenceSess
    /\ identities[h].fenceGen = snap.fenceGen

\* internal/app/adopt.go sameGhost (Role is outside AdoptLease's role-free state)
SameGhost(h, snap) == SamePlacement(h, snap)

\* internal/app/adopt.go:93 liveIn (returns matching handle or NONE)
LiveIn(b) ==
    IF \E h \in Handles : leases[h].live /\ leases[h].block = b
    THEN CHOOSE h \in Handles : leases[h].live /\ leases[h].block = b
    ELSE NONE

\* internal/app/incumbent.go:55 resolveIdentity
\* 1) Identity containing conv in Sessions; 2) live lease of same proc in block.
ResolveIdentity(b, p, c) ==
    IF \E h \in Handles : identities[h].exists /\ c \in identities[h].sessions
    THEN CHOOSE h \in Handles : identities[h].exists /\ c \in identities[h].sessions
    ELSE IF \E h \in Handles : leases[h].live /\ leases[h].block = b /\ leases[h].proc = p
         THEN CHOOSE h \in Handles : leases[h].live /\ leases[h].block = b /\ leases[h].proc = p
         ELSE NONE

\* internal/app/incumbent.go:74 heldElsewhere
HeldElsewhere(h, p) ==
    /\ h # NONE
    /\ leases[h].live
    /\ leases[h].proc # p

\* Pick a fresh unallocated handle (core.NameHandle / takenHandles)
FreeHandle ==
    IF \E h \in Handles : ~identities[h].exists
    THEN CHOOSE h \in Handles : ~identities[h].exists
    ELSE NONE

\* internal/store/identity.go:134 Fence.moved
MovedFenceGen(id, newSess) ==
    IF id.fenceSess # NONE /\ id.fenceSess # newSess
    THEN id.fenceGen + 1
    ELSE id.fenceGen

\* internal/store/identity.go:367-376 AcquireLease epoch computation
NextEpoch(h, p) ==
    LET base == IF identities[h].exists /\ identities[h].lastEpoch > 0
                THEN identities[h].lastEpoch + 1
                ELSE 1
    IN IF leases[h].live /\ leases[h].proc = p
       THEN leases[h].epoch
       ELSE IF leases[h].live
            THEN IF leases[h].epoch + 1 > base THEN leases[h].epoch + 1 ELSE base
            ELSE base

\* internal/store/identity.go:255 PutIdentity I1 guard
SessionConflict(targetH, conv) ==
    \E o \in Handles : o # targetH /\ identities[o].exists /\ conv \in identities[o].sessions

-----------------------------------------------------------------------------
(* Initial state                                                           *)
-----------------------------------------------------------------------------

EmptyId == [exists |-> FALSE, sessions |-> {}, currentConv |-> NONE,
            fenceSess |-> NONE, fenceGen |-> 0, lastEpoch |-> 0]

EmptyLease == [live |-> FALSE, block |-> NONE, sess |-> NONE,
               proc |-> NONE, epoch |-> 0, srvInst |-> 0, adopting |-> FALSE, labelOK |-> FALSE]

InitAdopter(a) ==
    [pc         |-> "idle",
     block      |-> "b1",
     proc       |-> IF a = "a1" THEN "p1" ELSE "p2",
     conv       |-> IF a = "a1" THEN "c1" ELSE "c2",
     sess       |-> "s1",
     probedOcc  |-> NoSnap,
     holderSnap |-> NoSnap,
     holderGone |-> FALSE,
     ghostSnap  |-> NoSnap,
     committed  |-> NoSnap,
     attempts   |-> 0]

Init ==
    /\ identities           = [h \in Handles |-> EmptyId]
    /\ leases               = [h \in Handles |-> EmptyLease]
    /\ procAlive            = [p \in Procs |-> TRUE]
    /\ serverInst           = 1
    /\ blockSess            = [b \in Blocks |-> "s1"]
    /\ paneLock             = [b \in Blocks |-> NONE]
    /\ paneLabel            = [b \in Blocks |-> NONE]
    /\ adopter              = [a \in Adopters |-> InitAdopter(a)]
    /\ departSnap           = [active |-> FALSE, handle |-> NONE, block |-> NONE,
                               proc |-> NONE, epoch |-> 0, conv |-> NONE]
    /\ departsDone          = 0
    /\ movesDone            = 0
    /\ badRelease           = FALSE
    /\ stoleLiveInc         = FALSE
    /\ staleEvict           = FALSE
    /\ reapedLiveGhost      = FALSE
    /\ supersededLabelStart = FALSE
    /\ supersededFinish     = FALSE
    /\ staleFinish          = FALSE
    /\ occupant             = [h \in Handles |-> FALSE]

\* Helper: canonical terminal adopter state (drops transient probe/commit snapshots)
TermAdopter(a, terminalPC) ==
    [adopter[a] EXCEPT !.pc = terminalPC, !.probedOcc = NoSnap,
                       !.holderSnap = NoSnap, !.holderGone = FALSE,
                       !.ghostSnap = NoSnap, !.committed = NoSnap, !.attempts = 0]

-----------------------------------------------------------------------------
(* Phase 1: Start & Probe (adopt.go:134 probeAdoption, NO lock)            *)
-----------------------------------------------------------------------------

StartAdopt(a, blk, conv) ==
    /\ adopter[a].pc = "idle"
    /\ procAlive[adopter[a].proc]
    /\ (a = "a1" => blk = "b1" /\ conv = "c1")
    /\ (a = "a2" => (blk = "b1" /\ conv = "c2") \/ (blk = "b2" /\ conv = "c1") \/ (blk = "b2" /\ conv = "c2"))
    /\ adopter' = [adopter EXCEPT ![a] =
          [@ EXCEPT !.pc = "probing", !.block = blk, !.conv = conv,
                    !.sess = blockSess[blk], !.attempts = 1]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* Same process p1 switches conversation in b1 (/clear: c1 -> c2), keeping its epoch
\* (adopt.go:380, incumbent.go:61-65, identity.go:373-374). Tests sameBinding's conv check
\* against a late SessionEnd of c1.
StartClear ==
    /\ adopter["a1"].pc = "done"
    /\ adopter["a1"].conv = "c1"
    /\ procAlive["p1"]
    /\ \E h \in Handles : leases[h].live /\ leases[h].proc = "p1" /\ leases[h].block = "b1"
    /\ adopter' = [adopter EXCEPT !["a1"] =
          [@ EXCEPT !.pc = "probing", !.block = "b1", !.conv = "c2",
                    !.sess = blockSess["b1"], !.attempts = 1]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* probeAdoption (adopt.go:134-255): reads agents, occupant in block,
\* holderGone verdict when heldElsewhere, and any provably dead/pre-restart
\* ghost lease in the target session (sampling current serverInst AFTER
\* reading leases, matching observeBinding -> serverRestarted).
ProbeAdoption(a) ==
    /\ adopter[a].pc = "probing"
    /\ LET blk    == adopter[a].block
           p      == adopter[a].proc
           conv   == adopter[a].conv
           occH   == LiveIn(blk)
           occS   == IF occH # NONE THEN SnapOf(occH) ELSE NoSnap
           ownH   == ResolveIdentity(blk, p, conv)
           held   == HeldElsewhere(ownH, p)
           hSnap  == IF held THEN SnapOf(ownH) ELSE NoSnap
           hGone  == IF held THEN ~procAlive[leases[ownH].proc] \/ leases[ownH].srvInst # serverInst ELSE FALSE
           curSess == blockSess[blk]
           ghostH == IF \E h \in Handles :
                           h # ownH /\ leases[h].live /\ leases[h].sess = curSess /\
                           (~procAlive[leases[h].proc] \/ leases[h].srvInst # serverInst)
                     THEN CHOOSE h \in Handles :
                           h # ownH /\ leases[h].live /\ leases[h].sess = curSess /\
                           (~procAlive[leases[h].proc] \/ leases[h].srvInst # serverInst)
                     ELSE NONE
           gSnap  == IF ghostH # NONE THEN SnapOf(ghostH) ELSE NoSnap
       IN adopter' = [adopter EXCEPT ![a] =
             [@ EXCEPT !.pc = "probed", !.sess = curSess,
                       !.probedOcc = occS, !.holderSnap = hSnap, !.holderGone = hGone,
                       !.ghostSnap = gSnap]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

-----------------------------------------------------------------------------
(* Phase 2: Commit (adopt.go:264 commitAdoption, UNDER LockLifecycle)      *)
(* Note: Commit holds LockLifecycle, NOT LockPane, so it may interleave    *)
(* while another adopter is inside ReconcileLabelDone (RenameBlock RPC).   *)
-----------------------------------------------------------------------------

CommitAdoption(a) ==
    /\ adopter[a].pc = "probed"
    /\ LET blk    == adopter[a].block
           p      == adopter[a].proc
           conv   == adopter[a].conv
           sess   == adopter[a].sess
           occH   == LiveIn(blk)
           pOcc   == adopter[a].probedOcc
           \* adopt.go:278 stale occupant check
           occStale == (occH # NONE) # pOcc.present \/ (occH # NONE /\ ~SamePlacement(occH, pOcc))
           ownH   == ResolveIdentity(blk, p, conv)
           held   == HeldElsewhere(ownH, p)
           hSnap  == adopter[a].holderSnap
           \* adopt.go:285 stale incumbent verdict check
           incStale == held /\ (~hSnap.present \/ ~SamePlacement(ownH, hSnap))
           \* adopt.go:288 incumbent still alive -> DuplicateSessionError
           incAlive == held /\ ~incStale /\ ~adopter[a].holderGone
           gSnap  == adopter[a].ghostSnap
           gH     == gSnap.handle
           \* adopt.go admitWithGhostReap: probed ghost still live but state changed -> errStaleProbe
           ghostStale == gSnap.present /\ gH # ownH /\ leases[gH].live /\ ~SameGhost(gH, gSnap)
       IN
       IF occStale \/ incStale \/ ghostStale THEN
          /\ IF adopter[a].attempts < MaxAttempts
             THEN adopter' = [adopter EXCEPT ![a] =
                    [@ EXCEPT !.pc = "probing", !.probedOcc = NoSnap,
                              !.holderSnap = NoSnap, !.holderGone = FALSE,
                              !.ghostSnap = NoSnap, !.committed = NoSnap, !.attempts = @ + 1]]
             ELSE adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "failed")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, occupant>>
       ELSE IF incAlive THEN
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "refused")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, occupant>>
       ELSE
          LET targetH == IF ownH # NONE THEN ownH ELSE FreeHandle
          IN
          /\ targetH # NONE
          /\ ~SessionConflict(targetH, conv)
          /\ LET ep == NextEpoch(targetH, p)
                 fg == IF identities[targetH].exists
                       THEN MovedFenceGen(identities[targetH], sess)
                       ELSE 0
                 again == ownH # NONE /\ leases[ownH].live /\ leases[ownH].block = blk
                 unfin == ownH # NONE /\ leases[ownH].live /\ leases[ownH].adopting
                 adoptingFlag == ~again \/ unfin
                 newSessions == IF identities[targetH].exists
                                THEN identities[targetH].sessions \cup {conv}
                                ELSE {conv}
                 newId == [exists      |-> TRUE,
                           sessions    |-> newSessions,
                           currentConv |-> conv,
                           fenceSess   |-> sess,
                           fenceGen    |-> fg,
                           lastEpoch   |-> IF identities[targetH].exists
                                           THEN identities[targetH].lastEpoch ELSE 0]
                 newLease == [live     |-> TRUE,
                              block    |-> blk,
                              sess     |-> sess,
                              proc     |-> p,
                              epoch    |-> ep,
                              srvInst  |-> serverInst,
                              adopting |-> adoptingFlag,
                              labelOK  |-> FALSE]
                 canReap == gSnap.present /\ gH # targetH /\ leases[gH].live /\ SameGhost(gH, gSnap)
                 commitSnap == [present   |-> TRUE,
                                handle    |-> targetH,
                                block     |-> blk,
                                sess      |-> sess,
                                proc      |-> p,
                                epoch     |-> ep,
                                srvInst   |-> serverInst,
                                conv      |-> conv,
                                fenceSess |-> sess,
                                fenceGen  |-> fg]
             IN
             \* Model both reaping an admission-blocking ghost (reapGhost=TRUE)
             \* and leaving a non-blocking ghost untouched (reapGhost=FALSE).
             \E reapGhost \in IF canReap THEN {TRUE, FALSE} ELSE {FALSE} :
                LET reapH == IF reapGhost THEN gH ELSE NONE
                    repH  == IF occH # NONE /\ occH # targetH /\ occH # reapH THEN occH ELSE NONE
                IN
                /\ identities' = [h \in Handles |->
                       IF h = targetH THEN newId
                       ELSE IF h = reapH \/ h = repH THEN [identities[h] EXCEPT !.lastEpoch = leases[h].epoch]
                       ELSE identities[h]]
                /\ leases' = [h \in Handles |->
                       IF h = targetH THEN newLease
                       ELSE IF h = reapH \/ h = repH THEN EmptyLease
                       ELSE leases[h]]
                /\ adopter' = [adopter EXCEPT ![a] =
                       [@ EXCEPT !.pc = "reconcile_label", !.probedOcc = NoSnap,
                                 !.holderSnap = NoSnap, !.holderGone = FALSE,
                                 !.ghostSnap = NoSnap, !.committed = commitSnap]]
                /\ stoleLiveInc' = (stoleLiveInc \/ (held /\ procAlive[leases[ownH].proc] /\ leases[ownH].srvInst = serverInst))
                /\ staleEvict' = (staleEvict \/ (repH # NONE /\ (~pOcc.present \/ ~SamePlacement(repH, pOcc))))
                /\ reapedLiveGhost' = (reapedLiveGhost \/ (reapH # NONE /\ procAlive[leases[reapH].proc] /\ leases[reapH].srvInst = serverInst))
                /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap, departsDone, movesDone,
                               badRelease, supersededLabelStart, supersededFinish, staleFinish, occupant>>

-----------------------------------------------------------------------------
(* Phase 3: Reconcile (adopt.go:474, NO LockLifecycle except finish)       *)
-----------------------------------------------------------------------------

\* labelPane step 1 (adopt.go:555-566): acquire LockPane(block), re-read record,
\* check sameBinding. If stale, release LockPane and return errSuperseded;
\* otherwise hold LockPane while RenameBlock RPC runs.
ReconcileLabelStart(a) ==
    /\ adopter[a].pc = "reconcile_label"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       /\ paneLock[c.block] = NONE
       /\ IF ~SameBinding(h, c) THEN
             /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "superseded")]
             /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                            departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                            supersededLabelStart, supersededFinish, staleFinish, occupant>>
          ELSE
             /\ paneLock' = [paneLock EXCEPT ![c.block] = a]
             /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_label_rpc"]]
             /\ supersededLabelStart' = (supersededLabelStart \/ ~SameBinding(h, c))
             /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLabel, departSnap,
                            departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                            supersededFinish, staleFinish, occupant>>

\* labelPane step 2a (adopt.go:567): RenameBlock RPC succeeds (LabelErr == nil)
\* and releases LockPane. Because LockLifecycle was NOT held during the RPC, a
\* replacement may have committed in between, so this write may land late; LockPane
\* forces the replacement's labelPane to run afterward and converge paneLabel[c.block]
\* whenever the replacement's own RenameBlock succeeds.
ReconcileLabelDone(a) ==
    /\ adopter[a].pc = "reconcile_label_rpc"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       /\ paneLock[c.block] = a
       /\ paneLabel' = [paneLabel EXCEPT ![c.block] = h]
       /\ leases' = IF SameBinding(h, c)
                    THEN [leases EXCEPT ![h].labelOK = TRUE]
                    ELSE leases
       /\ paneLock' = [paneLock EXCEPT ![c.block] = NONE]
       /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_finish"]]
       /\ UNCHANGED <<identities, procAlive, serverInst, blockSess, departSnap,
                      departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                      supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* labelPane step 2b (adopt.go:31-33,494,552,567): RenameBlock RPC fails with a
\* nonfatal Rex error (LabelErr != nil) and releases LockPane. paneLabel stays as
\* it was (possibly showing an earlier handle), labelOK stays FALSE, and Reconcile
\* still proceeds to admitHeld and finishAdoption.
ReconcileLabelFail(a) ==
    /\ adopter[a].pc = "reconcile_label_rpc"
    /\ LET c == adopter[a].committed
       IN
       /\ paneLock[c.block] = a
       /\ paneLock' = [paneLock EXCEPT ![c.block] = NONE]
       /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_finish"]]
       /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLabel, departSnap,
                      departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                      supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* admitHeld + finishAdoption (adopt.go:588-632):
\* stillCommitted checks samePlacement (nil), sameBinding (errStaleProbe), else errSuperseded.
\* Under LockLifecycle, clears Adopting via FinishAdoption(h, epoch).
ReconcileFinishAdoption(a) ==
    /\ adopter[a].pc = "reconcile_finish"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       IF SamePlacement(h, c) THEN
          /\ leases' = [leases EXCEPT ![h].adopting = FALSE]
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "done")]
          /\ staleFinish' = (staleFinish \/ ~SamePlacement(h, c))
          /\ supersededFinish' = (supersededFinish \/ ~SameBinding(h, c))
          /\ UNCHANGED <<identities, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, occupant>>
       ELSE IF SameBinding(h, c) THEN
          /\ IF adopter[a].attempts < MaxAttempts
             THEN adopter' = [adopter EXCEPT ![a] =
                    [@ EXCEPT !.pc = "probing", !.committed = NoSnap, !.attempts = @ + 1]]
             ELSE adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "failed")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, occupant>>
       ELSE
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "superseded")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, occupant>>

-----------------------------------------------------------------------------
(* Concurrent lifecycle actions: process crash, Rex restart, Store.Moved,  *)
(* Depart, stale-epoch ReleaseLease, and ForgetIdentity                    *)
-----------------------------------------------------------------------------

ProcessDies(p) ==
    /\ p = "p1"
    /\ procAlive[p]
    /\ \E h \in Handles : leases[h].live /\ leases[h].proc = p
    /\ procAlive' = [procAlive EXCEPT ![p] = FALSE]
    /\ UNCHANGED <<identities, leases, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

ServerRestarts ==
    /\ serverInst = 1
    /\ \E h \in Handles : leases[h].live
    /\ serverInst' = 2
    /\ UNCHANGED <<identities, leases, procAlive, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* followMoves -> Store.Moved (discovery.go:142, identity.go:439, UNDER LockLifecycle)
MoveBlockSession(h) ==
    /\ movesDone < 1
    /\ leases[h].live
    /\ leases[h].sess = "s1"
    /\ LET newGen == MovedFenceGen(identities[h], "s2")
           blk == leases[h].block
       IN
       /\ identities' = [identities EXCEPT ![h].fenceSess = "s2", ![h].fenceGen = newGen]
       /\ leases' = [leases EXCEPT ![h].sess = "s2"]
       /\ blockSess' = [blockSess EXCEPT ![blk] = "s2"]
       /\ movesDone' = movesDone + 1
       /\ UNCHANGED <<procAlive, serverInst, paneLock, paneLabel, adopter, departSnap, departsDone,
                      badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                      supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* Depart / SessionEnd reads binding outside LockLifecycle (lifecycle.go:132-184)
SnapshotDepart(h) ==
    /\ ~departSnap.active
    /\ departsDone < 1
    /\ leases[h].live
    /\ departSnap' = [active |-> TRUE, handle |-> h, block |-> leases[h].block,
                      proc |-> leases[h].proc, epoch |-> leases[h].epoch,
                      conv |-> identities[h].currentConv]
    /\ departsDone' = departsDone + 1
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter,
                   movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* releaseBound -> ReleaseLease (lifecycle.go:209, identity.go:405, UNDER LockLifecycle)
CommitDepart ==
    /\ departSnap.active
    /\ LET h == departSnap.handle
           snap == [present |-> TRUE, handle |-> h, block |-> departSnap.block,
                    sess |-> NONE, proc |-> departSnap.proc, epoch |-> departSnap.epoch,
                    srvInst |-> 0, conv |-> departSnap.conv, fenceSess |-> NONE, fenceGen |-> 0]
           cleared == [active |-> FALSE, handle |-> NONE, block |-> NONE,
                       proc |-> NONE, epoch |-> 0, conv |-> NONE]
       IN
       IF SameBinding(h, snap) /\ leases[h].epoch = departSnap.epoch THEN
          /\ identities' = [identities EXCEPT ![h].lastEpoch = leases[h].epoch]
          /\ leases' = [leases EXCEPT ![h] = EmptyLease]
          /\ departSnap' = cleared
          /\ badRelease' = (badRelease \/ ~SameBinding(h, snap) \/ leases[h].epoch # departSnap.epoch)
          /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departsDone, movesDone,
                         stoleLiveInc, staleEvict, reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, occupant>>
       ELSE
          /\ departSnap' = cleared
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departsDone,
                         movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, occupant>>

\* An occupant leaves state named for its handle while it runs: window notes,
\* activity recency (a personal agent's prompt), its ledger, inject log,
\* titles, and turn. The live guard is atomic with the write because the
\* writers that read h before writing (noteWindow, adopt.go; recordInject
\* and markAnnounced, inject.go) recheck under h's ledger lock that h still
\* holds the lease they read (stillLeased), and forgetting takes that lock
\* (forgetIdentity, lifecycle.go): a write read for an occupant since
\* forgotten never lands.
OccupantWrites(h) ==
    /\ leases[h].live
    /\ ~occupant[h]
    /\ occupant' = [occupant EXCEPT ![h] = TRUE]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish>>

\* ForgetIdentity (identity.go:483-512), first step: refuses a live handle and
\* removes every occupant-owned file. A removal that fails is a stutter here:
\* the identity stays and a later pass tries again.
ForgetOccupantState(h) ==
    /\ identities[h].exists
    /\ ~leases[h].live
    /\ occupant[h]
    /\ occupant' = [occupant EXCEPT ![h] = FALSE]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish>>

\* ForgetIdentity, commit point: the identity goes last, only once nothing
\* of the occupant is left.
ForgetDepartedIdentity(h) ==
    /\ identities[h].exists
    /\ ~leases[h].live
    /\ ~occupant[h]
    /\ identities' = [identities EXCEPT ![h] = EmptyId]
    /\ UNCHANGED <<leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap, departsDone,
                   movesDone, badRelease, stoleLiveInc, staleEvict, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, occupant>>

Done ==
    /\ \A a \in Adopters : adopter[a].pc \in {"done", "refused", "superseded", "failed"}
    /\ ~departSnap.active
    /\ UNCHANGED vars

Next ==
    \/ \E a \in Adopters, b \in Blocks, c \in Convs : StartAdopt(a, b, c)
    \/ StartClear
    \/ \E a \in Adopters : ProbeAdoption(a)
    \/ \E a \in Adopters : CommitAdoption(a)
    \/ \E a \in Adopters : ReconcileLabelStart(a)
    \/ \E a \in Adopters : ReconcileLabelDone(a)
    \/ \E a \in Adopters : ReconcileLabelFail(a)
    \/ \E a \in Adopters : ReconcileFinishAdoption(a)
    \/ \E p \in Procs : ProcessDies(p)
    \/ ServerRestarts
    \/ \E h \in Handles : MoveBlockSession(h)
    \/ \E h \in Handles : SnapshotDepart(h)
    \/ CommitDepart
    \/ \E h \in Handles : OccupantWrites(h)
    \/ \E h \in Handles : ForgetOccupantState(h)
    \/ \E h \in Handles : ForgetDepartedIdentity(h)
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

I1_UniqueSessionPerKind ==
    \A h1, h2 \in Handles :
        (h1 # h2 /\ identities[h1].exists /\ identities[h2].exists) =>
            (identities[h1].sessions \cap identities[h2].sessions = {})

I2_NoOrphanLease ==
    \A h \in Handles : leases[h].live => identities[h].exists

I3_AtMostOneLiveLeasePerBlock ==
    \A h1, h2 \in Handles :
        (h1 # h2 /\ leases[h1].live /\ leases[h2].live) =>
            leases[h1].block # leases[h2].block

I4_EpochMonotonicAndSafeRelease ==
    /\ ~badRelease
    /\ \A h \in Handles : leases[h].live => leases[h].epoch > identities[h].lastEpoch

\* A forgotten handle keeps nothing of its occupant, so the next agent given
\* it (an adoption that writes a fresh identity) starts clean (spec §4.3).
ForgottenLeavesNoOccupantState ==
    \A h \in Handles : ~identities[h].exists => ~occupant[h]

IncumbentWins == ~stoleLiveInc

StaleProbeNeverEvictsNewerOccupant == ~staleEvict

GhostReapNeverEvictsLiveAgent == ~reapedLiveGhost

\* labelPane never starts a RenameBlock RPC if sameBinding already failed under LockPane.
SupersededNeverStartsLabelWrite == ~supersededLabelStart

\* finishAdoption never clears Adopting or reports adopted if sameBinding failed (even if an
\* earlier RenameBlock finished late while a replacement committed concurrently).
SupersededNeverFinishesAdoption == ~supersededFinish

MovedAdoptionNeverFinishesStale == ~staleFinish

\* Final label convergence (conditional on successful RenameBlock, i.e., LabelErr == nil):
\* Once all adopters settle, LockPane is released unconditionally, and for every live
\* adopted handle whose RenameBlock succeeded (labelOK = TRUE), paneLabel[b] equals that
\* live handle (never stays on an earlier superseded late write). When RenameBlock fails
\* with a nonfatal LabelErr (adopt.go:31-33,494), adoption still completes with the prior
\* label displayed.
PaneLabelMatchesLiveAdopted ==
    (\A a \in Adopters : adopter[a].pc \in {"idle", "done", "refused", "superseded", "failed"}) =>
        \A b \in Blocks :
            /\ paneLock[b] = NONE
            /\ \A h \in Handles :
                   (leases[h].live /\ ~leases[h].adopting /\ leases[h].labelOK /\ leases[h].block = b) =>
                       paneLabel[b] = h

=============================================================================
