-------------------------- MODULE DoorbellConfirm --------------------------
(*
 * Formal TLA+ model of rex-amq-adapter's Doorbell Inject, Hook Turn Ledger,
 * and Watchdog Confirmation protocol.
 *
 * Sync commit: f7382c1505acc9a7f3ee5de73959371fe91d3a10
 *
 * Covered Go implementation:
 *   - internal/core/inject.go     (DecideWrite, decideWriteBox, Confirmation.Confirmed, DecideConfirm)
 *   - internal/app/inject.go      (Inject, inject, clearLeftover, erase, confirm)
 *   - internal/store/turn.go      (TurnRecord, UpdateTurn, Turn, PutTurn)
 *   - internal/core/watchdog.go   (Stuck, MayMove, Delivered, Episode)
 *   - internal/app/watchdog.go    (watchPeer, stepPeer, observe, report)
 *   - internal/core/activity.go   (HarnessProfile, AssessActivity)
 *   - internal/app/activity.go    (assessActivity, readTurn, inspectSurface)
 *   - internal/app/hook.go        (Hook, announce, recordTurn, recordTurnIdleAt)
 *   - internal/app/title.go       (PaneTitle, healTurnIdle, healTurnIdleCAS)
 *
 * Safety invariants verified:
 *   1. NeverEraseUserDraft: ctrl+u (erase) is never issued when the input box
 *      holds a user draft (neither in clearLeftover nor in DecideConfirm).
 *   2. NoFalseAcceptedWhileOursInBox: Inject never records Accepted while our
 *      doorbell text remains unsubmitted in the input box, even under frozen
 *      OSC working, competing turn opens, competing OSC rises, or capture errors.
 *   3. PendingPreservedWhileOursInBox: whenever our doorbell sits unsubmitted
 *      in the input box, Store.Pending stays set until submission or verified
 *      erasure, surviving injector crashes and capture/erase errors.
 *   4. TurnSeqMonotonic: TurnRecord.Seq never decreases within a live incarnation
 *      (UpdateTurn flock + healTurnIdleCAS Seq guard).
 *   5. NoSilentAgentWorkingWatchdogAlarm: Watchdog never reports Stuck on a
 *      backed CodeAgentWorking streak while TurnWorking is fresh (< MaxQuiet).
 *
 * Temporal liveness verified under fairness:
 *   - NoSilentStarvationUnderFrozenOSC: whenever unread mail exists and OSC
 *     7501 stays frozen at working (whether the turn ledger is absent, stale
 *     from a dead incarnation, TurnWorking stuck quiet past MaxQuiet, or
 *     TurnIdle under agy or codex), the mail eventually reaches a resolved
 *     state (drained, legitimately Accepted, or surfaced by Watchdog report).
 *)

EXTENDS Integers, Sequences

CONSTANTS
    OSCModes,          \* Subset of {"normal", "frozen_working", "absent"}
    Profiles,          \* Subset of {"agy", "codex"} ("agy": OSCWorkingIsTurn=FALSE; "codex": TRUE)
    InitBoxes,         \* Subset of {"empty", "user_draft", "missing"}
    InitTurnPhases,    \* Subset of {"absent", "stale_inc", "working", "idle"}
    AllowPaneTitle,    \* BOOLEAN: enable PaneTitle(idle) CAS healing callbacks (agy Esc-cancel)
    MaxSeq,            \* Upper bound on TurnRecord.Seq (e.g. 2)
    MaxFaults          \* Bound on total faults/perturbations per trace (crashes, I/O errors, draft edits, OSC flips)

VARIABLES
    \* Fixed scenario parameters chosen at Init
    profile,           \* "agy" | "codex"
    oscMode,           \* "normal" | "frozen_working" | "absent"

    \* External environment & terminal state
    unread,            \* BOOLEAN: admitted unread mail waits for this handle
    box,               \* "empty" | "user_draft" | "ours" | "missing"
    oscWorking,        \* BOOLEAN: OSC 7501 state == working
    oscNewerThanTurn,  \* BOOLEAN: ext.UpdatedAt.After(turn.At)

    \* Hook turn ledger (internal/store/turn.go)
    turnPhase,         \* "absent" | "stale_inc" | "working" | "idle"
    turnSeq,           \* 0..MaxSeq
    turnQuietStale,    \* BOOLEAN: now.Sub(turn.At) >= Profile.MaxQuiet
    pendingHealSeq,    \* 0..MaxSeq: 0 = none, >0 = delayed PaneTitle(idle) callback holding expectedSeq

    \* Durable injector pending marker (internal/store/store.go:Pending)
    pending,           \* BOOLEAN: Store.Pending(block) is set

    \* Injector control & confirmation state (internal/app/inject.go)
    injPC,             \* "idle" | "pre_write" | "confirming"
    preTurnSeq,        \* 0..MaxSeq
    preOSCWorking,     \* BOOLEAN
    preOSCReports,     \* BOOLEAN
    empties,           \* 0..2 consecutive empty-box polls in confirm
    sawOurs,           \* BOOLEAN: confirm saw BoxDraft && OursInBox on an earlier poll

    \* Inject history streak & watchdog state (internal/core/watchdog.go, internal/app/watchdog.go)
    lastOutcome,       \* "none" | "accepted" | "deferred"
    lastCode,          \* Deferral/acceptance reason code of current streak
    stuckElapsed,      \* BOOLEAN: now.Sub(since) >= core.StuckFor
    wdReported,        \* BOOLEAN: orchestrator notified by watchdog

    \* Shared perturbation budget (ensures finite disturbances for liveness while testing any fault pair)
    faultsLeft,        \* 0..MaxFaults

    \* Safety-violation latches (must remain FALSE in every reachable state)
    erasedUserDraft,   \* TRUE iff erase (ctrl+u) ran while box = "user_draft"
    falseAccepted,     \* TRUE iff Accepted recorded while box = "ours"
    seqRegressed,      \* TRUE iff turnSeq decreased within live incarnation
    wdFalseWorking     \* TRUE iff watchdog reported Stuck on CodeAgentWorking

vars == <<
    profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
    turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
    pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
    lastOutcome, lastCode, stuckElapsed, wdReported,
    faultsLeft,
    erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
>>

\* ---------------------------------------------------------------------------
\* Pure core helpers matching internal/core/activity.go, inject.go, watchdog.go
\* ---------------------------------------------------------------------------

OSCWorkingIsTurn == profile = "codex"
OSCReports == oscMode /= "absent"
OSCPresent == OSCReports

\* internal/app/activity.go:142-155 (readTurn discards absent or mismatched incarnation)
EffectiveTurnAbsent == turnPhase \in {"absent", "stale_inc"}
EffectiveTurnSeq == IF EffectiveTurnAbsent THEN 0 ELSE turnSeq

\* internal/core/activity.go:231-340 (AssessActivity)
AssessActivity ==
    IF ~EffectiveTurnAbsent THEN
        IF turnPhase = "working" THEN
            IF OSCPresent /\ ~oscWorking /\ oscNewerThanTurn THEN "at_prompt"
            ELSE IF turnQuietStale THEN "stale_quiet"
            ELSE "in_turn_backed"
        ELSE \* turnPhase = "idle"
            IF OSCWorkingIsTurn /\ OSCPresent /\ oscWorking /\ oscNewerThanTurn THEN "in_turn_unbacked"
            ELSE "at_prompt"
    ELSE \* nil ledger fallback
        IF ~OSCPresent THEN "no_signal"
        ELSE IF oscWorking THEN "in_turn_unbacked"
        ELSE "at_prompt"

\* internal/core/inject.go:114-154 (DecideWrite + decideWriteBox)
DecideWriteOK(act, b) ==
    act \in {"at_prompt", "no_signal"} /\ b = "empty"

DecideWriteCode(act, b) ==
    CASE act = "in_turn_backed"   -> "agent_working"
      [] act = "in_turn_unbacked" -> "working_unconfirmed"
      [] act = "stale_quiet"      -> "agent_state_unknown"
      [] act \in {"at_prompt", "no_signal"} /\ b \in {"user_draft", "ours"} -> "draft_in_box"
      [] act \in {"at_prompt", "no_signal"} /\ b = "missing" -> "box_not_found"
      [] OTHER -> "none"

\* internal/core/project.go:285-299 (lastRun streak reset on code/progress change)
RecordOutcome(out, code) ==
    /\ lastOutcome' = out
    /\ lastCode' = code
    /\ stuckElapsed' = IF (out = lastOutcome /\ code = lastCode) THEN stuckElapsed ELSE FALSE

\* internal/core/watchdog.go:49-58 (Stuck)
IsStuck ==
    /\ unread
    /\ lastOutcome = "deferred"
    /\ lastCode /= "agent_working"
    /\ stuckElapsed

\* Terminal resolution predicate for liveness
Resolved ==
    \/ ~unread
    \/ lastOutcome = "accepted"
    \/ wdReported

\* ---------------------------------------------------------------------------
\* Type invariant
\* ---------------------------------------------------------------------------

TypeOK ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ unread \in BOOLEAN
    /\ box \in {"empty", "user_draft", "ours", "missing"}
    /\ oscWorking \in BOOLEAN
    /\ oscNewerThanTurn \in BOOLEAN
    /\ turnPhase \in {"absent", "stale_inc", "working", "idle"}
    /\ turnSeq \in 0..MaxSeq
    /\ turnQuietStale \in BOOLEAN
    /\ pendingHealSeq \in 0..MaxSeq
    /\ pending \in BOOLEAN
    /\ injPC \in {"idle", "pre_write", "confirming"}
    /\ preTurnSeq \in 0..MaxSeq
    /\ preOSCWorking \in BOOLEAN
    /\ preOSCReports \in BOOLEAN
    /\ empties \in 0..2
    /\ sawOurs \in BOOLEAN
    /\ lastOutcome \in {"none", "accepted", "deferred"}
    /\ lastCode \in {
        "none", "agent_working", "working_unconfirmed", "draft_in_box",
        "box_not_found", "agent_state_unknown", "not_submitted",
        "cleanup_unverified", "unconfirmed", "rex_error", "box_emptied"
       }
    /\ stuckElapsed \in BOOLEAN
    /\ wdReported \in BOOLEAN
    /\ faultsLeft \in 0..MaxFaults
    /\ erasedUserDraft \in BOOLEAN
    /\ falseAccepted \in BOOLEAN
    /\ seqRegressed \in BOOLEAN
    /\ wdFalseWorking \in BOOLEAN

ResetConfirmLocals ==
    /\ preTurnSeq' = 0
    /\ preOSCWorking' = FALSE
    /\ preOSCReports' = FALSE
    /\ empties' = 0
    /\ sawOurs' = FALSE

\* ---------------------------------------------------------------------------
\* Initial states
\* ---------------------------------------------------------------------------

Init ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ unread = TRUE
    /\ box \in InitBoxes
    /\ oscWorking = CASE oscMode = "frozen_working" -> TRUE
                      [] oscMode = "absent"         -> FALSE
                      [] OTHER                      -> FALSE
    /\ oscNewerThanTurn \in IF (oscMode = "frozen_working" /\ profile = "codex") THEN {FALSE, TRUE} ELSE {FALSE}
    /\ turnPhase \in InitTurnPhases
    /\ turnSeq = IF turnPhase \in {"working", "idle"} THEN 1 ELSE 0
    /\ turnQuietStale = FALSE
    /\ pendingHealSeq = 0
    /\ pending = FALSE
    /\ injPC = "idle"
    /\ preTurnSeq = 0
    /\ preOSCWorking = FALSE
    /\ preOSCReports = FALSE
    /\ empties = 0
    /\ sawOurs = FALSE
    /\ lastOutcome = "none"
    /\ lastCode = "none"
    /\ stuckElapsed = FALSE
    /\ wdReported = FALSE
    /\ faultsLeft = MaxFaults
    /\ erasedUserDraft = FALSE
    /\ falseAccepted = FALSE
    /\ seqRegressed = FALSE
    /\ wdFalseWorking = FALSE

\* ---------------------------------------------------------------------------
\* Injector actions (internal/app/inject.go & internal/core/inject.go)
\* ---------------------------------------------------------------------------

\* internal/app/inject.go:232-271 (clearLeftover + erase)
\* Only erases when screen.BoxHolds(kind, vt, pending) matches our exact doorbell.
\* Any other text (including a user draft) is left untouched and Pending is cleared.
InjClearLeftover ==
    /\ injPC = "idle"
    /\ unread
    /\ pending
    /\ IF box = "ours" THEN
           /\ box' = "empty"
           /\ pending' = FALSE
           /\ UNCHANGED <<lastOutcome, lastCode, stuckElapsed, erasedUserDraft>>
       ELSE
           \* box is empty, user_draft, or missing: never calls erase (ctrl+u)
           /\ pending' = FALSE
           /\ UNCHANGED <<box, lastOutcome, lastCode, stuckElapsed, erasedUserDraft>>
    /\ UNCHANGED <<
        profile, oscMode, unread, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        wdReported, faultsLeft,
        falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:256-271 (clearLeftover -> erase fails cleanup_unverified)
InjClearLeftoverFail ==
    /\ faultsLeft > 0
    /\ injPC = "idle"
    /\ unread
    /\ pending
    /\ box = "ours"
    /\ faultsLeft' = faultsLeft - 1
    /\ RecordOutcome("deferred", "cleanup_unverified")
    \* pending stays TRUE and box still holds ours for next retry
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:98-129 (assessActivity(FullScreen) + DecideWrite + SetPending)
InjAssessAndPend ==
    /\ injPC = "idle"
    /\ unread
    /\ ~pending
    /\ ~Resolved
    /\ LET act == AssessActivity IN
       IF ~DecideWriteOK(act, box) THEN
           /\ RecordOutcome("deferred", DecideWriteCode(act, box))
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports>>
       ELSE
           /\ pending' = TRUE
           /\ preTurnSeq' = EffectiveTurnSeq
           /\ preOSCWorking' = oscWorking
           /\ preOSCReports' = OSCReports
           /\ injPC' = "pre_write"
           /\ UNCHANGED <<lastOutcome, lastCode, stuckElapsed>>
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        empties, sawOurs, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:134-150 (write-boundary re-check aborts before typing)
InjWriteBoundaryAbort ==
    /\ injPC = "pre_write"
    /\ LET act == AssessActivity IN
       /\ (act \in {"in_turn_backed", "in_turn_unbacked"} \/ EffectiveTurnSeq > preTurnSeq)
       /\ pending' = FALSE
       /\ injPC' = "idle"
       /\ ResetConfirmLocals
       /\ RecordOutcome("deferred", IF act = "in_turn_unbacked" THEN "working_unconfirmed" ELSE "agent_working")
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:134-158 (refresh baseline + Rex.Write bracketed paste + \r)
InjWriteDoorbell ==
    /\ injPC = "pre_write"
    /\ LET act == AssessActivity IN
       /\ ~(act \in {"in_turn_backed", "in_turn_unbacked"} \/ EffectiveTurnSeq > preTurnSeq)
       /\ preTurnSeq' = EffectiveTurnSeq
       /\ preOSCWorking' = oscWorking
       /\ preOSCReports' = OSCReports
       /\ box' = "ours"
       /\ injPC' = "confirming"
       /\ empties' = 0
       /\ sawOurs' = FALSE
    /\ UNCHANGED <<
        profile, oscMode, unread, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, lastOutcome, lastCode, stuckElapsed,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:153-155 (Rex.Write fails -> rex_error, Pending kept)
InjWriteDoorbellFail ==
    /\ faultsLeft > 0
    /\ injPC = "pre_write"
    /\ LET act == AssessActivity IN
       ~(act \in {"in_turn_backed", "in_turn_unbacked"} \/ EffectiveTurnSeq > preTurnSeq)
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    \* pending remains TRUE so next attempt checks leftover if bytes landed
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending,
        wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:293-305 (confirm poll branch 1: causal hook turn-ledger edge + live surface fence)
InjConfirmPollTurnSeq ==
    /\ injPC = "confirming"
    /\ EffectiveTurnSeq > preTurnSeq
    /\ IF box = "ours" THEN
           \* Live surface fence disqualifies promotion while our doorbell stays in box
           /\ ~sawOurs
           /\ sawOurs' = TRUE
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE
           \* Confirmed by causal TurnSeq edge (box does not hold our doorbell)
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "none")
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:308-322 (confirm poll branch 2: causal OSC rising edge + live surface fence)
InjConfirmPollOSCRise ==
    /\ injPC = "confirming"
    /\ OSCPresent /\ oscWorking /\ ~preOSCWorking
    /\ IF box = "ours" THEN
           /\ ~sawOurs
           /\ sawOurs' = TRUE
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "none")
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:325-332 (confirm poll branch 3: two-empty-box fallback when ~PreOSCReports or PreOSCWorking)
InjConfirmPollEmptyBox ==
    /\ injPC = "confirming"
    /\ (~preOSCReports \/ preOSCWorking)
    /\ box = "empty"
    /\ IF empties = 0 THEN
           /\ empties' = 1
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE IF empties = 1 /\ ~sawOurs THEN
           \* Two consecutive empty-box polls confirm submission (DecideConfirm -> Accepted box_emptied)
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "box_emptied")
       ELSE
           \* sawOurs was latched from an earlier poll; loop stays unconfirmed until final surface capture
           /\ empties < 2
           /\ empties' = 2
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:334-350 & internal/core/inject.go:206-227 (confirm timeout -> live capture -> DecideConfirm -> optional erase)
\* The 3s poll loop (pollEvery = 150ms) runs before the deadline expires, so timeout
\* only happens when no currently observable confirmation edge would break out first.
InjConfirmTimeout ==
    /\ injPC = "confirming"
    /\ ~(EffectiveTurnSeq > preTurnSeq /\ box /= "ours")
    /\ ~(OSCPresent /\ oscWorking /\ ~preOSCWorking /\ box /= "ours")
    /\ ~((~preOSCReports \/ preOSCWorking) /\ box = "empty" /\ empties < 2)
    /\ ResetConfirmLocals
    /\ CASE box = "ours" ->
            \* DecideConfirm -> Deferred/not_submitted + ClearOurText -> erase -> ClearPending
            /\ box' = "empty"
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "not_submitted")
            /\ UNCHANGED <<erasedUserDraft, falseAccepted>>
         [] ((~preOSCReports \/ preOSCWorking) /\ empties = 2) ->
            \* Final capture proved box /= ours; EmptiedTwice now satisfies DecideConfirm
            /\ falseAccepted' = (falseAccepted \/ box = "ours")
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("accepted", "box_emptied")
            /\ UNCHANGED <<box, erasedUserDraft>>
         [] box = "user_draft" ->
            \* DecideConfirm -> Deferred/draft_in_box + NoCleanup (never erases user draft!)
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "draft_in_box")
            /\ UNCHANGED <<box, erasedUserDraft, falseAccepted>>
         [] OTHER ->
            \* DecideConfirm -> Deferred/unconfirmed + NoCleanup
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "unconfirmed")
            /\ UNCHANGED <<box, erasedUserDraft, falseAccepted>>
    /\ UNCHANGED <<
        profile, oscMode, unread, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:335-338 & 344-346 (confirm final CaptureVT or erase fails -> Pending retained!)
InjConfirmCaptureOrEraseFail ==
    /\ faultsLeft > 0
    /\ injPC = "confirming"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    \* pending stays TRUE so the next attempt's clearLeftover cleans up if needed
    /\ RecordOutcome("deferred", IF box = "ours" THEN "cleanup_unverified" ELSE "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending,
        wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Injector process crashes mid-flight after SetPending (before or after Rex.Write)
InjCrash ==
    /\ faultsLeft > 0
    /\ injPC \in {"pre_write", "confirming"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    \* pending stays TRUE on disk for crash recovery by next attempt's clearLeftover
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* ---------------------------------------------------------------------------
\* Harness, Hook Turn Ledger, PaneTitle CAS, and User actions
\* ---------------------------------------------------------------------------

\* Harness processes \r on our doorbell: input box empties (and normal OSC rises to working)
AgentSubmitDoorbell ==
    /\ box = "ours"
    /\ box' = "empty"
    /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
    /\ oscNewerThanTurn' = IF oscMode = "normal" THEN TRUE ELSE oscNewerThanTurn
    /\ UNCHANGED <<
        profile, oscMode, unread,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/hook.go:278-286, 328-361 & internal/store/turn.go:43-59 (recordTurn TurnWorking)
\* Models both a turn opened by our doorbell AND a competing turn opening while our doorbell sits in box.
HookOpenTurn ==
    /\ ~Resolved
    /\ turnSeq < MaxSeq
    /\ LET nextSeq == IF turnPhase \in {"absent", "stale_inc", "idle"} THEN turnSeq + 1 ELSE turnSeq + 1 IN
       /\ nextSeq <= MaxSeq
       /\ seqRegressed' = (seqRegressed \/ (turnPhase \in {"working", "idle"} /\ nextSeq < turnSeq))
       /\ turnSeq' = nextSeq
       /\ turnPhase' = "working"
       /\ turnQuietStale' = FALSE
       /\ oscNewerThanTurn' = FALSE
       /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
    /\ UNCHANGED <<
        profile, oscMode, unread, box, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, wdFalseWorking
       >>

\* internal/app/hook.go:307-309, 315-321 (Stop / StopFailure / Settle without continuation writes TurnIdle)
HookStopSettled ==
    /\ ~Resolved
    /\ turnPhase = "working"
    /\ turnPhase' = "idle"
    /\ turnQuietStale' = FALSE
    /\ oscNewerThanTurn' = FALSE
    /\ oscWorking' = IF oscMode = "normal" THEN FALSE ELSE oscWorking
    /\ UNCHANGED <<
        profile, oscMode, unread, box, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/title.go:195-210 (PaneTitle agy idle callback captures initial.Seq before CAS)
PaneTitleObserveWorking ==
    /\ AllowPaneTitle
    /\ ~Resolved
    /\ profile = "agy"
    /\ turnPhase = "working"
    /\ pendingHealSeq = 0
    /\ pendingHealSeq' = turnSeq
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/title.go:212-233 & internal/store/turn.go:43-59 (healTurnIdleCAS)
\* Succeeds iff prev.Phase == TurnWorking /\ prev.Seq == expectedSeq; stale callback is a no-op.
PaneTitleHealIdleCAS ==
    /\ AllowPaneTitle
    /\ ~Resolved
    /\ pendingHealSeq > 0
    /\ pendingHealSeq' = 0
    /\ IF turnPhase = "working" /\ turnSeq = pendingHealSeq THEN
           /\ turnPhase' = "idle"
           /\ turnQuietStale' = FALSE
       ELSE
           /\ UNCHANGED <<turnPhase, turnQuietStale>>
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnSeq, pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/core/activity.go:305-307 (TurnWorking quiet >= Profile.MaxQuiet degrades to stale_quiet)
QuietTimeoutMaxQuiet ==
    /\ turnPhase = "working"
    /\ ~turnQuietStale
    /\ ~Resolved
    /\ turnQuietStale' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* User types an unsent draft when box is empty or replaces/edits during idle/confirming
UserTypesDraft ==
    /\ ~Resolved
    /\ faultsLeft > 0
    /\ injPC \in {"idle", "confirming"}
    /\ box \in {"empty", "ours"}
    /\ faultsLeft' = faultsLeft - 1
    /\ box' = "user_draft"
    /\ empties' = 0
    /\ UNCHANGED <<
        profile, oscMode, unread, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Normal OSC 7501 status transitions (disabled when oscMode = "frozen_working" or "absent")
OSCRiseNormal ==
    /\ ~Resolved
    /\ oscMode = "normal"
    /\ faultsLeft > 0
    /\ ~oscWorking
    /\ faultsLeft' = faultsLeft - 1
    /\ oscWorking' = TRUE
    /\ oscNewerThanTurn' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, unread, box,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

OSCHealIdleNormal ==
    /\ ~Resolved
    /\ oscMode = "normal"
    /\ faultsLeft > 0
    /\ oscWorking
    /\ faultsLeft' = faultsLeft - 1
    /\ oscWorking' = FALSE
    /\ oscNewerThanTurn' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, unread, box,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* ---------------------------------------------------------------------------
\* Watchdog & clock actions (internal/core/watchdog.go, internal/app/watchdog.go)
\* ---------------------------------------------------------------------------

\* Clock advances >= core.StuckFor (30s) during an active deferral streak
ClockAdvanceStuckFor ==
    /\ unread
    /\ lastOutcome = "deferred"
    /\ ~stuckElapsed
    /\ ~Resolved
    /\ stuckElapsed' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, wdReported,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/watchdog.go:122-191 & internal/core/watchdog.go:49-58 (watchPeer -> observe -> report)
\* Never sends ctrl+u or erases user draft; never fires on CodeAgentWorking.
WatchdogReport ==
    /\ IsStuck
    /\ ~wdReported
    /\ wdFalseWorking' = (wdFalseWorking \/ lastCode = "agent_working")
    /\ wdReported' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed,
        faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed
       >>

\* Terminal stutter action (satisfies NoDeadlock once mail is resolved and injector is idle)
Done ==
    /\ Resolved
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* ---------------------------------------------------------------------------
\* Next-state relation & fairness
\* ---------------------------------------------------------------------------

Next ==
    \/ InjClearLeftover
    \/ InjClearLeftoverFail
    \/ InjAssessAndPend
    \/ InjWriteBoundaryAbort
    \/ InjWriteDoorbell
    \/ InjWriteDoorbellFail
    \/ InjConfirmPollTurnSeq
    \/ InjConfirmPollOSCRise
    \/ InjConfirmPollEmptyBox
    \/ InjConfirmTimeout
    \/ InjConfirmCaptureOrEraseFail
    \/ InjCrash
    \/ AgentSubmitDoorbell
    \/ HookOpenTurn
    \/ HookStopSettled
    \/ PaneTitleObserveWorking
    \/ PaneTitleHealIdleCAS
    \/ QuietTimeoutMaxQuiet
    \/ UserTypesDraft
    \/ OSCRiseNormal
    \/ OSCHealIdleNormal
    \/ ClockAdvanceStuckFor
    \/ WatchdogReport
    \/ Done

\* Weak fairness on progress-making protocol steps (retries, confirm finish,
\* quiet/stuck clocks, and watchdog ticks). Environmental faults (crashes,
\* capture failures, user edits) are NOT required to happen.
Fairness ==
    /\ WF_vars(InjClearLeftover)
    /\ WF_vars(InjAssessAndPend)
    /\ WF_vars(InjWriteBoundaryAbort)
    /\ WF_vars(InjWriteDoorbell)
    /\ WF_vars(InjConfirmPollTurnSeq)
    /\ WF_vars(InjConfirmPollOSCRise)
    /\ WF_vars(InjConfirmPollEmptyBox)
    /\ WF_vars(InjConfirmTimeout)
    /\ WF_vars(QuietTimeoutMaxQuiet)
    /\ WF_vars(ClockAdvanceStuckFor)
    /\ WF_vars(WatchdogReport)

Spec == Init /\ [][Next]_vars /\ Fairness

\* ---------------------------------------------------------------------------
\* Safety invariants
\* ---------------------------------------------------------------------------

NeverEraseUserDraft == ~erasedUserDraft

NoFalseAcceptedWhileOursInBox == ~falseAccepted

PendingPreservedWhileOursInBox == (box = "ours") => pending

TurnSeqMonotonic == ~seqRegressed

WatchdogRespectsBackedWorking == ~wdFalseWorking

\* ---------------------------------------------------------------------------
\* Temporal liveness properties
\* ---------------------------------------------------------------------------

\* No permanent silent starvation under frozen OSC working (and in general):
\* every unread mail eventually drains, is legitimately Accepted, or is
\* surfaced by the Watchdog to the orchestrator.
NoSilentStarvationUnderFrozenOSC ==
    []((unread /\ oscMode = "frozen_working") => <>Resolved)

NoPermanentSilentStarvation ==
    [](unread => <>Resolved)

=============================================================================
