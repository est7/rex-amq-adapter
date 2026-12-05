-------------------------- MODULE DoorbellConfirm --------------------------
(*
 * Formal TLA+ model of rex-amq-adapter's Doorbell Inject, Hook Turn Ledger,
 * and Watchdog Confirmation protocol.
 *
 * Sync commit: a2aa4ffdb19d6a206ff1d4ae72c29eb64f04d490
 *
 * Covered Go implementation:
 *   - internal/core/inject.go     (DecideWrite, decideWriteBox, Confirmation.Confirmed, DecideConfirm)
 *   - internal/app/inject.go      (Inject, inject, clearLeftover, eraseIfOurs, confirm)
 *   - internal/store/turn.go      (TurnRecord, UpdateTurn, Turn, PutTurn)
 *   - internal/core/watchdog.go   (Stuck, MayMove, Delivered, Episode)
 *   - internal/app/watchdog.go    (watchdog, watchPeer, stepPeer, observe, report, watchStuckDelivery, checkUnsupervisedStuck)
 *   - internal/core/gateway.go    (Stealth)
 *   - internal/core/activity.go   (AssessActivity, fed detect's Verdict and the profile's Tuning)
 *   - internal/app/activity.go    (assessActivity, readTurn, inspectBox)
 *   - internal/detect/evaluate.go (Evaluate: Verdict.Box, OursInBox, MayHoldDoorbell)
 *   - internal/app/hook.go        (Hook, announce, recordTurn, recordTurnIdleAt)
 *   - internal/app/title.go       (PaneTitle, healTurnIdle, healTurnIdleCAS)
 *
 * Oracle assumption. The box is modelled as "empty", "ours" or "user_draft",
 * and one exact OursInBox check tells "ours" from "user_draft". Since OWL-37
 * goal 02 the Go code splits that check in two:
 *   - where the model fences (confirm's turn-ledger and OSC edges, the
 *     timeout outcome, keeping Pending), Go reads MayHoldDoorbell, which
 *     holds for every box whose rows are the doorbell's text with only line
 *     breaks added, each break swallowing any part of the run of spaces it
 *     falls in: whatever the renderer's geometry, whenever the model's box
 *     is "ours" the fence holds;
 *   - where the model erases (eraseIfOurs before ctrl+u), Go reads
 *     OursInBox, which holds only when every plausible layout of the
 *     doorbell draws the rows: never for "user_draft" (short of an
 *     identical screen), and not for an "ours" wrapped where the profile's
 *     geometry cannot tell it from an edit. That case is left in the box,
 *     reported not_submitted, with Pending kept.
 * So Go's runs are the model's with some erases withheld: the safety
 * invariants carry over, and cleanup liveness is claimed only for
 * unambiguous layouts.
 *
 * Indivisible RPC / step boundaries modeled faithfully:
 *   - clearLeftover calls eraseIfOurs (inject.go:233-286):
 *       1) inspectBox(CaptureVT) + OursInBox (InjClearLeftoverCapture)
 *       2) SendKeys("ctrl+u") (InjEraseSendKeys) — derives erasedUserDraft from actual box at keypress
 *       3) CaptureVT verification (InjEraseVerify / InjEraseVerifyCaptureFail -> rex_error /
 *          InjEraseVerifyInterrupted -> cleanup_unverified) — clears Pending only when box verified empty
 *   - confirm-timeout cleanup calls inspectBox -> DecideConfirm -> eraseIfOurs (inject.go:349-375):
 *       1) timeout inspectBox + DecideConfirm (InjConfirmTimeoutCapture -> pre_erase_timeout)
 *       2) immediate pre-erase inspectBox + OursInBox (InjPreEraseTimeoutCapture -> erase_timeout,
 *          or abort without ctrl+u and re-classify if user typed or box emptied)
 *       3) SendKeys("ctrl+u") (InjEraseSendKeys)
 *       4) CaptureVT verification (InjEraseVerify / InjEraseVerifyCaptureFail / InjEraseVerifyInterrupted)
 *   - Readiness check vs mailbox admission vs SetPending split across:
 *       1) assessActivity(FullScreen) + DecideWrite (InjAssessReady)
 *       2) admit() empty -> Accepted/nothing_unread without Pending or PTY write (InjAdmitEmpty),
 *          admit() error -> Deferred/inbox_unreadable (InjAdmitFail),
 *          or admit() non-empty -> retain admitted IDs (InjAdmitNonEmpty, injPC = "set_pending")
 *       3) Store.SetPending -> Pending set (InjSetPending) or Deferred/state_unwritable (InjSetPendingFail)
 *          without PTY write; MailboxDrain can still occur between admit() and SetPending.
 *   - Concurrent mailbox drain (MailboxDrain) can flip unread TRUE -> FALSE at any step.
 *   - Hook working updates separate explicit turn opens (HookOpenTurn, increments Seq) from
 *     same-sequence working heartbeats (HookWorkingHeartbeat, e.g. EventPostTool, refreshes At
 *     without incrementing Seq or creating a TurnSeq confirmation edge).
 *   - Watchdog & Inject stuck-delivery escalation cover both supervised non-stealth peers
 *     (role = "worker", via watchPeer -> report) and Stealth/unsupervised roles (role = "stealth",
 *     personal/consultant, via watchStuckDelivery + checkUnsupervisedStuck -> desktop alert +
 *     LockHealth Episode dedup, watchdog.go:53-62, 621-719, inject.go:43), including persistence
 *     or send failure retries (WatchdogReportFail).
 *)

EXTENDS Integers, Sequences

CONSTANTS
    OSCModes,                 \* Subset of {"normal", "frozen_working", "absent"}
    Profiles,                 \* Subset of {"agy", "codex"} ("agy": OSCWorkingIsTurn=FALSE; "codex": TRUE)
    Roles,                    \* Subset of {"worker", "stealth"} ("stealth": personal/consultant)
    InitBoxes,                \* Subset of {"empty", "user_draft", "missing"}
    InitTurnPhases,           \* Subset of {"absent", "stale_inc", "working", "idle"}
    AllowPaneTitle,           \* BOOLEAN: enable PaneTitle(idle) CAS healing callbacks (agy Esc-cancel)
    AllowUserEditDuringErase, \* BOOLEAN: TRUE models residual external Rex CaptureVT -> SendKeys("ctrl+u") IPC gap
    AllowDrain,               \* BOOLEAN: enable concurrent MailboxDrain (S3-3)
    MaxSeq,                   \* Upper bound on TurnRecord.Seq (e.g. 2)
    MaxFaults                 \* Bound on total faults/perturbations per trace

VARIABLES
    \* Fixed scenario parameters chosen at Init
    profile,           \* "agy" | "codex"
    oscMode,           \* "normal" | "frozen_working" | "absent"
    role,              \* "worker" | "stealth"

    \* External environment & terminal state
    unread,            \* BOOLEAN: wake-eligible admitted unread mail waits (len(wakeEligible(admit())) > 0);
                       \* passive-only non-urgent unread mail abstracts to unread = FALSE (inject.go:121-127)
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
    injPC,             \* "idle" | "erase_leftover" | "verify_erase_leftover"
                       \* | "admit" | "set_pending" | "pre_write" | "confirming"
                       \* | "pre_erase_timeout" | "erase_timeout" | "verify_erase_timeout"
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
    erasedUserDraft,   \* TRUE iff SendKeys("ctrl+u") arrived while box = "user_draft"
    falseAccepted,     \* TRUE iff Accepted recorded while box = "ours"
    seqRegressed,      \* TRUE iff turnSeq decreased within live incarnation
    wdFalseWorking     \* TRUE iff watchdog reported Stuck on CodeAgentWorking

vars == <<
    profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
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

\* internal/core/watchdog.go:53-74 & internal/core/project.go:285-299:
\* Unbroken streaks of non-working deferrals preserve StuckFor progress even when
\* deferral codes alternate (e.g. not_submitted <-> unconfirmed); Accepted or
\* backed CodeAgentWorking resets stuckElapsed.
IsNonWorkingDeferred(out, code) ==
    out = "deferred" /\ code /= "agent_working"

RecordOutcome(out, code) ==
    /\ lastOutcome' = out
    /\ lastCode' = code
    /\ stuckElapsed' = IF (IsNonWorkingDeferred(lastOutcome, lastCode) /\ IsNonWorkingDeferred(out, code))
                       THEN stuckElapsed
                       ELSE FALSE

\* internal/core/watchdog.go:49-58 (Stuck)
IsStuck ==
    /\ unread
    /\ lastOutcome = "deferred"
    /\ lastCode /= "agent_working"
    /\ stuckElapsed

\* internal/app/watchdog.go:53-62, 621-719 & internal/app/inject.go:43:
\* Both supervised workers (watchPeer -> report) and Stealth/unsupervised roles
\* (watchStuckDelivery + checkUnsupervisedStuck -> desktop alert + Episode dedup)
\* escalate IsStuck without touching backed working turns.
WatchdogEligible == role \in {"worker", "stealth"}

\* Terminal resolution predicate for liveness
Resolved ==
    \/ ~unread
    \/ lastOutcome = "accepted"
    \/ wdReported

ResetConfirmLocals ==
    /\ preTurnSeq' = 0
    /\ preOSCWorking' = FALSE
    /\ preOSCReports' = FALSE
    /\ empties' = 0
    /\ sawOurs' = FALSE

\* ---------------------------------------------------------------------------
\* Type invariant
\* ---------------------------------------------------------------------------

TypeOK ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ role \in Roles
    /\ unread \in BOOLEAN
    /\ box \in {"empty", "user_draft", "ours", "missing"}
    /\ oscWorking \in BOOLEAN
    /\ oscNewerThanTurn \in BOOLEAN
    /\ turnPhase \in {"absent", "stale_inc", "working", "idle"}
    /\ turnSeq \in 0..MaxSeq
    /\ turnQuietStale \in BOOLEAN
    /\ pendingHealSeq \in 0..MaxSeq
    /\ pending \in BOOLEAN
    /\ injPC \in {
        "idle", "erase_leftover", "verify_erase_leftover",
        "admit", "set_pending", "pre_write", "confirming",
        "pre_erase_timeout", "erase_timeout", "verify_erase_timeout"
       }
    /\ preTurnSeq \in 0..MaxSeq
    /\ preOSCWorking \in BOOLEAN
    /\ preOSCReports \in BOOLEAN
    /\ empties \in 0..2
    /\ sawOurs \in BOOLEAN
    /\ lastOutcome \in {"none", "accepted", "deferred"}
    /\ lastCode \in {
        "none", "agent_working", "working_unconfirmed", "draft_in_box",
        "box_not_found", "agent_state_unknown", "not_submitted",
        "cleanup_unverified", "unconfirmed", "rex_error", "box_emptied",
        "nothing_unread", "inbox_unreadable", "state_unwritable"
       }
    /\ stuckElapsed \in BOOLEAN
    /\ wdReported \in BOOLEAN
    /\ faultsLeft \in 0..MaxFaults
    /\ erasedUserDraft \in BOOLEAN
    /\ falseAccepted \in BOOLEAN
    /\ seqRegressed \in BOOLEAN
    /\ wdFalseWorking \in BOOLEAN

\* ---------------------------------------------------------------------------
\* Initial states
\* ---------------------------------------------------------------------------

Init ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ role \in Roles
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

\* Step 1 of clearLeftover -> eraseIfOurs — internal/app/inject.go:233-271 (CaptureVT + OursInBox).
\* If OursInBox matches, transitions to erase_leftover; SendKeys("ctrl+u") is a separate Rex RPC.
\* Otherwise leaves the box untouched and clears Pending.
InjClearLeftoverCapture ==
    /\ injPC = "idle"
    /\ unread
    /\ pending
    /\ IF box = "ours" THEN
           /\ injPC' = "erase_leftover"
           /\ UNCHANGED <<pending>>
       ELSE
           /\ pending' = FALSE
           /\ UNCHANGED <<injPC>>
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 2 of eraseIfOurs (shared by clearLeftover and confirm-timeout) — internal/app/inject.go:272 (SendKeys("ctrl+u")).
\* Derives erasedUserDraft directly from the actual terminal box when ctrl+u arrives.
InjEraseSendKeys ==
    /\ injPC \in {"erase_leftover", "erase_timeout"}
    /\ erasedUserDraft' = (erasedUserDraft \/ box = "user_draft")
    /\ box' = IF box \in {"ours", "user_draft"} THEN "empty" ELSE box
    /\ injPC' = IF injPC = "erase_leftover" THEN "verify_erase_leftover" ELSE "verify_erase_timeout"
    /\ UNCHANGED <<
        profile, oscMode, role, unread, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 2 failure — internal/app/inject.go:272-274 (SendKeys fails -> rex_error, Pending kept).
InjEraseSendKeysFail ==
    /\ faultsLeft > 0
    /\ injPC \in {"erase_leftover", "erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 of eraseIfOurs — internal/app/inject.go:278-286, 244, 375 (CaptureVT verification + ClearPending).
\* Only clears Pending if detect's Verdict.Box == BoxEmpty; otherwise returns deferred/cleanup_unverified with Pending kept.
InjEraseVerify ==
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ IF box = "empty" THEN
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ IF injPC = "verify_erase_timeout" THEN
                  RecordOutcome("deferred", "not_submitted")
              ELSE
                  UNCHANGED <<lastOutcome, lastCode, stuckElapsed>>
       ELSE
           \* Box did not empty (e.g. user typed again before verify): keep Pending, defer cleanup_unverified
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("deferred", "cleanup_unverified")
           /\ UNCHANGED <<pending>>
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 failure A — internal/app/inject.go:263-266, 374-378 (CaptureVT RPC fails during erase verify -> rex_error, Pending kept).
InjEraseVerifyCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 failure B — internal/app/inject.go:260-262 (sleep wait interrupted by ctx.Done() -> cleanup_unverified, Pending kept).
InjEraseVerifyInterrupted ==
    /\ faultsLeft > 0
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "cleanup_unverified")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:98-115 (assessActivity(FullScreen) + DecideWrite; captures baseline before admit)
InjAssessReady ==
    /\ injPC = "idle"
    /\ unread
    /\ ~pending
    /\ ~Resolved
    /\ LET act == AssessActivity IN
       IF ~DecideWriteOK(act, box) THEN
           /\ RecordOutcome("deferred", DecideWriteCode(act, box))
           /\ UNCHANGED <<injPC, preTurnSeq, preOSCWorking, preOSCReports>>
       ELSE
           /\ preTurnSeq' = EffectiveTurnSeq
           /\ preOSCWorking' = oscWorking
           /\ preOSCReports' = OSCReports
           /\ injPC' = "admit"
           /\ UNCHANGED <<lastOutcome, lastCode, stuckElapsed>>
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, empties, sawOurs, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:117-128 (admit + wakeEligible finds 0 wake-eligible unread -> Accepted/nothing_unread with NO Pending and NO PTY write)
InjAdmitEmpty ==
    /\ injPC = "admit"
    /\ ~unread
    /\ falseAccepted' = (falseAccepted \/ box = "ours")
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("accepted", "nothing_unread")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:117-129 (admit fails reading inbox -> Deferred/inbox_unreadable, or any held waking reminder settling -> Deferred/reminder_settling even in mixed cohorts, with NO Pending and NO PTY write)
InjAdmitFail ==
    /\ faultsLeft > 0
    /\ injPC = "admit"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "inbox_unreadable")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:117-130 (admit + wakeEligible returns non-empty wake-eligible IDs; injector retains IDs before SetPending)
\* Concurrent MailboxDrain may still drain the mailbox while injPC = "set_pending".
InjAdmitNonEmpty ==
    /\ injPC = "admit"
    /\ unread
    /\ injPC' = "set_pending"
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:127-129 (Store.SetPending succeeds -> Pending recorded before write-boundary check)
InjSetPending ==
    /\ injPC = "set_pending"
    /\ pending' = TRUE
    /\ injPC' = "pre_write"
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:127-129 (Store.SetPending fails -> Deferred/state_unwritable with NO Pending and NO PTY write)
InjSetPendingFail ==
    /\ faultsLeft > 0
    /\ injPC = "set_pending"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "state_unwritable")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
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
        profile, oscMode, role, unread, oscWorking, oscNewerThanTurn,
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
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:293-305 (confirm poll branch 1: causal hook turn-ledger edge + live surface fence)
InjConfirmPollTurnSeq ==
    /\ injPC = "confirming"
    /\ EffectiveTurnSeq > preTurnSeq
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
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
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "box_emptied")
       ELSE
           /\ empties < 2
           /\ empties' = 2
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:349-358 & internal/core/inject.go:206-227 (confirm timeout -> live capture -> DecideConfirm).
\* If box = "ours" (ClearOurText), enters pre_erase_timeout where eraseIfOurs re-verifies immediately before ctrl+u.
InjConfirmTimeoutCapture ==
    /\ injPC = "confirming"
    /\ ~(EffectiveTurnSeq > preTurnSeq /\ box /= "ours")
    /\ ~(OSCPresent /\ oscWorking /\ ~preOSCWorking /\ box /= "ours")
    /\ ~((~preOSCReports \/ preOSCWorking) /\ box = "empty" /\ empties < 2)
    /\ CASE box = "ours" ->
            \* DecideConfirm -> ClearOurText; enters eraseIfOurs fresh pre-erase capture (inject.go:359)
            /\ injPC' = "pre_erase_timeout"
            /\ ResetConfirmLocals
            /\ UNCHANGED <<pending, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
         [] ((~preOSCReports \/ preOSCWorking) /\ empties = 2) ->
            /\ falseAccepted' = (falseAccepted \/ box = "ours")
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("accepted", "box_emptied")
         [] box = "user_draft" ->
            \* DecideConfirm -> Deferred/draft_in_box + NoCleanup (never schedules erase!)
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("deferred", "draft_in_box")
            /\ UNCHANGED <<falseAccepted>>
         [] OTHER ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("deferred", "unconfirmed")
            /\ UNCHANGED <<falseAccepted>>
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:265-271, 359-372 (eraseIfOurs immediate pre-erase CaptureVT + OursInBox).
\* If box still holds ours, proceeds directly to SendKeys("ctrl+u"); if the user typed a draft
\* or the box emptied since InjConfirmTimeoutCapture, aborts with zero keystrokes and re-classifies
\* conservatively (EmptiedTwice cleared) before dropping Pending.
InjPreEraseTimeoutCapture ==
    /\ injPC = "pre_erase_timeout"
    /\ CASE box = "ours" ->
            /\ injPC' = "erase_timeout"
            /\ UNCHANGED <<pending, lastOutcome, lastCode, stuckElapsed>>
         [] box = "user_draft" ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "draft_in_box")
         [] OTHER ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "unconfirmed")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:265-268 (eraseIfOurs pre-erase CaptureVT fails -> rex_error, Pending retained)
InjPreEraseTimeoutCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC = "pre_erase_timeout"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:350-353 (confirm final CaptureVT fails -> rex_error, Pending retained)
InjConfirmCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC = "confirming"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Injector process crashes mid-flight after SetPending (or mid-erase)
InjCrash ==
    /\ faultsLeft > 0
    /\ injPC \in {"pre_write", "confirming", "pre_erase_timeout", "erase_leftover", "verify_erase_leftover", "erase_timeout", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    \* pending stays TRUE on disk for crash recovery by next attempt's clearLeftover
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* ---------------------------------------------------------------------------
\* Harness, Mailbox, Hook Turn Ledger, PaneTitle CAS, and User actions
\* ---------------------------------------------------------------------------

\* Concurrent mailbox drain (e.g. agent ran `mail drain` in-band before or during Inject)
MailboxDrain ==
    /\ AllowDrain
    /\ unread
    /\ ~Resolved
    /\ unread' = FALSE
    /\ UNCHANGED <<
        profile, oscMode, role, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Harness processes \r on our doorbell: input box empties (and normal OSC rises to working)
AgentSubmitDoorbell ==
    /\ box = "ours"
    /\ box' = "empty"
    /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
    /\ oscNewerThanTurn' = IF oscMode = "normal" THEN TRUE ELSE oscNewerThanTurn
    /\ UNCHANGED <<
        profile, oscMode, role, unread,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/hook.go:279-283, 328-361 & internal/store/turn.go:43-59 (recordTurn TurnWorking, new turn)
\* Explicit turn open (EventPrompt / PreInvocation#0, or transitioning from absent/stale_inc/idle -> working): increments Seq.
HookOpenTurn ==
    /\ ~Resolved
    /\ turnSeq < MaxSeq
    /\ LET nextSeq == turnSeq + 1 IN
       /\ seqRegressed' = (seqRegressed \/ (turnPhase \in {"working", "idle"} /\ nextSeq < turnSeq))
       /\ turnSeq' = nextSeq
       /\ turnPhase' = "working"
       /\ turnQuietStale' = FALSE
       /\ oscNewerThanTurn' = FALSE
       /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, wdFalseWorking
       >>

\* internal/app/hook.go:284-285, 341-357 (recordTurn TurnWorking with forceNewTurn=false, e.g. EventPostTool)
\* Same-sequence liveness refresh: preserves Seq (works even at turnSeq = MaxSeq, does NOT create a TurnSeq
\* confirmation edge) and refreshes At (clears turnQuietStale and oscNewerThanTurn).
HookWorkingHeartbeat ==
    /\ ~Resolved
    /\ faultsLeft > 0
    /\ turnPhase = "working"
    /\ (turnQuietStale \/ oscNewerThanTurn)
    /\ faultsLeft' = faultsLeft - 1
    /\ turnQuietStale' = FALSE
    /\ oscNewerThanTurn' = FALSE
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking,
        turnPhase, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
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
        profile, oscMode, role, unread, box, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnSeq, pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/core/activity.go:305-307 (TurnWorking quiet >= Profile.MaxQuiet degrades to stale_quiet)
QuietTimeoutMaxQuiet ==
    /\ turnPhase = "working"
    /\ ~turnQuietStale
    /\ ~Resolved
    /\ turnQuietStale' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* User types an unsent draft when box is empty or replaces/edits our doorbell.
\* Always allowed during pre_erase_timeout (proving eraseIfOurs aborts without ctrl+u).
\* When AllowUserEditDuringErase = TRUE, also allowed across the external Rex RPC gap
\* between eraseIfOurs's CaptureVT returning and SendKeys("ctrl+u") arriving.
UserTypesDraft ==
    /\ ~Resolved
    /\ faultsLeft > 0
    /\ injPC \in (
        IF AllowUserEditDuringErase THEN
            {"idle", "admit", "set_pending", "confirming", "pre_erase_timeout", "erase_leftover", "erase_timeout", "verify_erase_leftover", "verify_erase_timeout"}
        ELSE
            {"idle", "admit", "set_pending", "confirming", "pre_erase_timeout"}
       )
    /\ box \in {"empty", "ours"}
    /\ faultsLeft' = faultsLeft - 1
    /\ box' = "user_draft"
    /\ empties' = 0
    /\ UNCHANGED <<
        profile, oscMode, role, unread, oscWorking, oscNewerThanTurn,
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
        profile, oscMode, role, unread, box,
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
        profile, oscMode, role, unread, box,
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
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/watchdog.go:53-62, 122-191, 547-574, 621-754 & internal/app/inject.go:43 & internal/core/watchdog.go:49-58
\* Escalates stuck delivery for both supervised non-stealth peers (orchestrator/other-family/desktop)
\* and Stealth/unsupervised roles (desktop + LockHealth Episode dedup from watchdog and Inject).
WatchdogReport ==
    /\ WatchdogEligible
    /\ IsStuck
    /\ ~wdReported
    /\ wdFalseWorking' = (wdFalseWorking \/ lastCode = "agent_working")
    /\ wdReported' = TRUE
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed
       >>

\* internal/app/watchdog.go:555-561 (watchdog report sendSystem or PutEpisode fails; retried on next tick)
WatchdogReportFail ==
    /\ WatchdogEligible
    /\ IsStuck
    /\ ~wdReported
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ UNCHANGED <<
        profile, oscMode, role, unread, box, oscWorking, oscNewerThanTurn,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Terminal stutter action (satisfies NoDeadlock once mail is resolved and injector is idle)
Done ==
    /\ Resolved
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* Stealth-role stuck stutter (prevents spurious NoDeadlock so TLC reports the true liveness violation)
StealthStuckStutter ==
    /\ ~WatchdogEligible
    /\ IsStuck
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* ---------------------------------------------------------------------------
\* Next-state relation & fairness
\* ---------------------------------------------------------------------------

Next ==
    \/ InjClearLeftoverCapture
    \/ InjEraseSendKeys
    \/ InjEraseSendKeysFail
    \/ InjEraseVerify
    \/ InjEraseVerifyCaptureFail
    \/ InjEraseVerifyInterrupted
    \/ InjAssessReady
    \/ InjAdmitEmpty
    \/ InjAdmitFail
    \/ InjAdmitNonEmpty
    \/ InjSetPending
    \/ InjSetPendingFail
    \/ InjWriteBoundaryAbort
    \/ InjWriteDoorbell
    \/ InjWriteDoorbellFail
    \/ InjConfirmPollTurnSeq
    \/ InjConfirmPollOSCRise
    \/ InjConfirmPollEmptyBox
    \/ InjConfirmTimeoutCapture
    \/ InjPreEraseTimeoutCapture
    \/ InjPreEraseTimeoutCaptureFail
    \/ InjConfirmCaptureFail
    \/ InjCrash
    \/ MailboxDrain
    \/ AgentSubmitDoorbell
    \/ HookOpenTurn
    \/ HookWorkingHeartbeat
    \/ HookStopSettled
    \/ PaneTitleObserveWorking
    \/ PaneTitleHealIdleCAS
    \/ QuietTimeoutMaxQuiet
    \/ UserTypesDraft
    \/ OSCRiseNormal
    \/ OSCHealIdleNormal
    \/ ClockAdvanceStuckFor
    \/ WatchdogReport
    \/ WatchdogReportFail
    \/ Done
    \/ StealthStuckStutter

\* Weak fairness on progress-making protocol steps (retries, erase completion,
\* admission, SetPending, confirm finish, quiet/stuck clocks, and eligible watchdog ticks).
\* MailboxDrain, crashes, capture/storage/report failures, and user edits are NOT fair.
Fairness ==
    /\ WF_vars(InjClearLeftoverCapture)
    /\ WF_vars(InjEraseSendKeys)
    /\ WF_vars(InjEraseVerify)
    /\ WF_vars(InjAssessReady)
    /\ WF_vars(InjAdmitEmpty)
    /\ WF_vars(InjAdmitNonEmpty)
    /\ WF_vars(InjSetPending)
    /\ WF_vars(InjWriteBoundaryAbort)
    /\ WF_vars(InjWriteDoorbell)
    /\ WF_vars(InjConfirmPollTurnSeq)
    /\ WF_vars(InjConfirmPollOSCRise)
    /\ WF_vars(InjConfirmPollEmptyBox)
    /\ WF_vars(InjConfirmTimeoutCapture)
    /\ WF_vars(InjPreEraseTimeoutCapture)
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
