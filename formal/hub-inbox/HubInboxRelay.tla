--------------------------- MODULE HubInboxRelay ---------------------------
(*
 * TLA+ specification of the rex-amq-adapter Hub <-> Epic durable inbox and
 * --op-id crash-recovery protocol for both narrator-to-personal mail and
 * Operator-to-narrator relay.
 *
 * Sync commit: f50fa2ed428eecf251419fe2f0f6faead47860fc
 *
 * Covered source files and functions:
 *   - internal/store/hubinbox.go:
 *       AppendHubInbox, LockHubInboxOp, HubInbox, normalizeHubInboxDelivery,
 *       HubInboxDelivery, PutHubInboxDelivery, ClearHubInboxAttempt
 *   - internal/app/hubinbox.go:
 *       narratorOpKey, keepNarratorMail, narratorRetry, noteNarratorAttempt,
 *       clearNarratorAttempt, noteNarratorDelivery, findDeliveredByToken
 *   - internal/app/managed.go:
 *       managed.post (lines 184-370, Hub-linked narrator --op-id orchestration)
 *   - internal/app/hubsend.go:
 *       SendToNarrator, relayedAlready
 *   - internal/app/gateway.go:
 *       Env.post (lines 290-357, AMQ.Post and outbox recovery)
 *
 * Scope & bounds:
 *   - Models one (Hub, Epic, opID) scope (Channel = "narrator") or one
 *     (Hub, "operator", opID) scope (Channel = "operator"), with two possible
 *     normalized request payloads ("r1" first, "r2" conflicting) and two
 *     delivery targets ("t1" initial, "t2" after personal failover or narrator
 *     revival).
 *   - Models torn-line writer crashes and repair on inbox.jsonl, LockHubInboxOp
 *     serialization, per-attempt DeliveryAttempted markers, parent SIGKILL
 *     leaving orphan AMQ child processes, partial AMQ writes (inbox without
 *     outbox), explicit per-retry mailbox reconciliation outcomes (found,
 *     uncertain, clean_negative), and optionally unreadable/corrupt sidecar
 *     reads (AllowSidecarError = TRUE).
 *   - Bounds amqSpawned <= 2 so both legitimate retry after a clean failure
 *     and a duplicate resend are observable while keeping the state space
 *     finite.
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Channel,           \* "narrator" (managed.post + hubinbox.go) or "operator" (hubsend.go)
    AllowSidecarError  \* BOOLEAN: model sidecar read/decode error (sidecarErr != nil)

ASSUME Channel \in {"narrator", "operator"}
ASSUME AllowSidecarError \in BOOLEAN

Targets == {"t1", "t2"}
Requests == {"r1", "r2"}
SidecarStates == {"absent", "attempted", "delivered", "hub_only"}
ReconcileOutcomes == {"none", "found", "uncertain", "clean_negative"}
CallerPcs == {
    "idle",
    "retry_reconciled",
    "ready_hub_only",
    "ready_to_attempt",
    "attempt_marked",
    "amq_running",
    "post_failed_reconcile",
    "post_delivered"
}

VARIABLES
    tornTail,               \* BOOLEAN: inbox.jsonl ends with an unterminated line
    inboxEntry,             \* "none" | "r1" | "r2": durable synced entry for this opID
    accepted,               \* BOOLEAN: AppendHubInbox returned nil error (f.Sync done)
    acceptedHashes,         \* SUBSET Requests: request hashes ever admitted for this opID
    sidecar,                \* SidecarStates: on-disk delivered/<token>.json state
    sidecarAttemptedTarget, \* "none" | Targets: AttemptedTo recorded in sidecar
    sidecarCorrupt,         \* BOOLEAN: readJSON(sidecar) returns sidecarErr != nil
    currentTarget,          \* Targets: currently resolved live recipient/narrator
    callerPc,               \* CallerPcs: active caller holding LockHubInboxOp (or "idle")
    callerTarget,           \* "none" | Targets: recipient chosen before LockHubInboxOp
    reconcileOutcome,       \* ReconcileOutcomes: per-retry mailbox scan outcome
    retryObsSidecar,        \* "none" | "absent" | "attempted" | "uncertain": sidecar observed by retry
    retryTrueSidecar,       \* "none" | SidecarStates: true on-disk sidecar when retry ran
    retrySidecarCorrupt,    \* BOOLEAN: whether retry hit sidecarErr != nil
    attemptIsRetry,         \* BOOLEAN: current delivery attempt originated from retry
    amqInFlight,            \* [Targets -> 0..2]: live or orphan AMQ child processes
    amqSpawned,             \* 0..2: total AMQ.Post invocations for this opID
    amqInbox,               \* [Targets -> 0..2]: messages written to target's AMQ mailbox
    amqOutbox,              \* 0..2: messages written to narrator sender's BoxSent
    everSettledHubOnly,     \* BOOLEAN: entry settled as DeliveryHubOnly
    everSettledDelivered    \* BOOLEAN: entry settled as DeliveryDelivered

vars == <<
    tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
    sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
    callerTarget, reconcileOutcome, retryObsSidecar, retryTrueSidecar,
    retrySidecarCorrupt, attemptIsRetry, amqInFlight, amqSpawned, amqInbox,
    amqOutbox, everSettledHubOnly, everSettledDelivered
>>

ResetRetryCtx ==
    /\ reconcileOutcome' = "none"
    /\ retryObsSidecar' = "none"
    /\ retryTrueSidecar' = "none"
    /\ retrySidecarCorrupt' = FALSE
    /\ attemptIsRetry' = FALSE

KeepRetryCtx ==
    UNCHANGED <<reconcileOutcome, retryObsSidecar, retryTrueSidecar, retrySidecarCorrupt, attemptIsRetry>>

Init ==
    /\ tornTail = FALSE
    /\ inboxEntry = "none"
    /\ accepted = FALSE
    /\ acceptedHashes = {}
    /\ sidecar = "absent"
    /\ sidecarAttemptedTarget = "none"
    /\ sidecarCorrupt = FALSE
    /\ currentTarget = "t1"
    /\ callerPc = "idle"
    /\ callerTarget = "none"
    /\ reconcileOutcome = "none"
    /\ retryObsSidecar = "none"
    /\ retryTrueSidecar = "none"
    /\ retrySidecarCorrupt = FALSE
    /\ attemptIsRetry = FALSE
    /\ amqInFlight = [t \in Targets |-> 0]
    /\ amqSpawned = 0
    /\ amqInbox = [t \in Targets |-> 0]
    /\ amqOutbox = 0
    /\ everSettledHubOnly = FALSE
    /\ everSettledDelivered = FALSE

(* Helper: what Store.HubInbox / Store.HubInboxDelivery observe on read.
 * Maps to internal/store/hubinbox.go:246-268, 296-342 and internal/app/hubsend.go:156:
 * when readJSON or normalizeHubInboxDelivery fails (sidecarCorrupt),
 * Store.HubInbox marks DeliveryUncertain and HubInboxDelivery returns err != nil. *)
ObservedSidecar ==
    IF sidecarCorrupt THEN "uncertain" ELSE sidecar

ObservedAttempted ==
    IF sidecarCorrupt THEN "none" ELSE sidecarAttemptedTarget

(* Helper: mailboxes scanned during retry reconciliation.
 * Narrator (internal/app/hubinbox.go:263-271, 523-534): when sidecar has no
 * AttemptedTo (absent or sidecarErr != nil), scans BoxSent and all personal
 * mailboxes; otherwise scans BoxSent and AttemptedTo \cup {currentTarget}.
 * Operator (internal/app/hubsend.go:164-165): scans only
 * uniqueHandles(d.AttemptedTo, [narr.Handle]). *)
RetryScanTargets ==
    IF Channel = "narrator" THEN
        IF ObservedAttempted = "none"
        THEN Targets
        ELSE {ObservedAttempted, currentTarget}
    ELSE
        IF ObservedAttempted = "none"
        THEN {currentTarget}
        ELSE {ObservedAttempted, currentTarget}

RetryTokenPresent ==
    \/ (Channel = "narrator" /\ amqOutbox > 0)
    \/ (\E t \in RetryScanTargets : amqInbox[t] > 0)

(* 1. Torn trailing line in inbox.jsonl from a writer dying mid-WriteAt
 * (internal/store/hubinbox.go:155-161, 184). Never affects already-synced
 * entries, and never returns accepted. *)
AppendTornCrash ==
    /\ callerPc = "idle"
    /\ ~tornTail
    /\ tornTail' = TRUE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 2a. First accepted AppendHubInbox with a live target
 * (internal/store/hubinbox.go:125-195, hubinbox.go:223-240, hubsend.go:143-151).
 * Truncates any torn tail, syncs complete newline-terminated entry. *)
AppendFirstLive ==
    /\ callerPc = "idle"
    /\ inboxEntry = "none"
    /\ tornTail' = FALSE
    /\ inboxEntry' = "r1"
    /\ accepted' = TRUE
    /\ acceptedHashes' = acceptedHashes \cup {"r1"}
    /\ callerPc' = "ready_to_attempt"
    /\ callerTarget' = currentTarget
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        sidecar, sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 2b. First accepted narrator AppendHubInbox when no personal agent is live
 * (internal/app/route.go:253-260, managed.go:242-247, 272-273). *)
AppendFirstHubOnly ==
    /\ Channel = "narrator"
    /\ callerPc = "idle"
    /\ inboxEntry = "none"
    /\ tornTail' = FALSE
    /\ inboxEntry' = "r1"
    /\ accepted' = TRUE
    /\ acceptedHashes' = acceptedHashes \cup {"r1"}
    /\ callerPc' = "ready_hub_only"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        sidecar, sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 3. Conflicting retry (different RequestHash / payload or caller) refused
 * with fault.Conflict "op_id_reused"
 * (internal/app/hubinbox.go:249-255, internal/app/hubsend.go:148-150). *)
RetryConflictRefused ==
    /\ callerPc = "idle"
    /\ inboxEntry /= "none"
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 4a. Narrator settles Hub-only entry without spawning AMQ
 * (internal/app/managed.go:351, internal/app/hubinbox.go:370-374). *)
NoteNarratorHubOnly ==
    /\ Channel = "narrator"
    /\ callerPc = "ready_hub_only"
    /\ sidecar' = "hub_only"
    /\ sidecarAttemptedTarget' = "none"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledHubOnly' = TRUE
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledDelivered
       >>

(* 4b. Sidecar write fails or parent crashes before DeliveryHubOnly is persisted
 * (internal/app/hubinbox.go:398-400): entry stays in inbox as DeliveryPending. *)
NoteNarratorHubOnlySidecarFail ==
    /\ Channel = "narrator"
    /\ callerPc = "ready_hub_only"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 5a. Persist DeliveryAttempted before spawning AMQ
 * (internal/app/managed.go:275, hubinbox.go:338-348, hubsend.go:181-184). *)
NoteAttemptMark ==
    /\ callerPc = "ready_to_attempt"
    /\ sidecar' = "attempted"
    /\ sidecarAttemptedTarget' = callerTarget
    /\ sidecarCorrupt' = FALSE
    /\ callerPc' = "attempt_marked"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, currentTarget,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 5b. Persisting DeliveryAttempted fails: --op-id refuses to spawn AMQ
 * (internal/app/managed.go:277-283, internal/app/hubsend.go:185-187). *)
NoteAttemptFail ==
    /\ callerPc = "ready_to_attempt"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 6. Parent crashes before spawning AMQ (releasing LockHubInboxOp). *)
ParentCrashBeforeAMQ ==
    /\ callerPc \in {"retry_reconciled", "ready_to_attempt", "attempt_marked"}
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 7. Spawn AMQ.Post subprocess carrying the durable Delivery token
 * (internal/app/managed.go:288, hubsend.go:204, gateway.go:338). *)
SpawnAMQPost ==
    /\ callerPc = "attempt_marked"
    /\ amqSpawned < 2
    /\ amqInFlight[callerTarget] < 2
    /\ amqSpawned' = amqSpawned + 1
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ + 1]
    /\ callerPc' = "amq_running"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInbox, amqOutbox, everSettledHubOnly, everSettledDelivered
       >>

(* 8. Adapter parent receives SIGKILL while AMQ child is still running:
 * kernel releases LockHubInboxOp; orphan AMQ child stays in amqInFlight. *)
ParentCrashDuringAMQ ==
    /\ callerPc = "amq_running"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 9a. AMQ child exits with error before writing any mailbox. *)
AMQChildFailClean ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ callerPc' = "post_failed_reconcile"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 9b. AMQ child writes recipient inbox, then crashes before outbox/stdout
 * (internal/app/gateway.go:338-349, deliveredThenKilled scenario). *)
AMQChildDeliverInboxThenFail ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInbox[callerTarget] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![callerTarget] = @ + 1]
    /\ callerPc' = "post_failed_reconcile"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, amqOutbox, everSettledHubOnly, everSettledDelivered
       >>

(* 9c. AMQ child delivers inbox + outbox and returns sent.ID != "" (or Env.post
 * recovers sent.ID from BoxSent at internal/app/gateway.go:342). *)
AMQChildDeliverAndSucceed ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInbox[callerTarget] < 2
    /\ amqOutbox < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![callerTarget] = @ + 1]
    /\ amqOutbox' = IF Channel = "narrator" THEN amqOutbox + 1 ELSE amqOutbox
    /\ callerPc' = "post_delivered"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, everSettledHubOnly, everSettledDelivered
       >>

(* 10a. Orphan AMQ child (from a killed parent) delivers to target inbox. *)
OrphanAMQDeliver(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInbox[t] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![t] = @ + 1]
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 10b. Orphan AMQ child exits cleanly without delivering. *)
OrphanAMQFail(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 11a. Post-error reconciliation finds delivered copy in mailbox
 * (internal/app/managed.go:290-292, internal/app/hubsend.go:207-211). *)
PostFailRecover ==
    /\ callerPc = "post_failed_reconcile"
    /\ (amqInbox[callerTarget] > 0 \/ (Channel = "narrator" /\ amqOutbox > 0))
    /\ callerPc' = "post_delivered"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 11b. Post-error reconciliation sees mailbox read error (uncertain = TRUE):
 * keeps DeliveryAttempted intact on disk
 * (internal/app/managed.go:293-294, internal/app/hubsend.go:213-215). *)
PostFailUncertain ==
    /\ callerPc = "post_failed_reconcile"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 11c. Post-error reconciliation confirms clean negative after AMQ exited:
 * ClearHubInboxAttempt removes DeliveryAttempted sidecar
 * (internal/app/managed.go:298, hubsend.go:214, store/hubinbox.go:353-366). *)
PostFailCleanNegativeClear ==
    /\ callerPc = "post_failed_reconcile"
    /\ amqInbox[callerTarget] = 0
    /\ (Channel = "operator" \/ amqOutbox = 0)
    /\ IF sidecar = "attempted" /\ ~sidecarCorrupt THEN
           /\ sidecar' = "absent"
           /\ sidecarAttemptedTarget' = "none"
       ELSE
           UNCHANGED <<sidecar, sidecarAttemptedTarget>>
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecarCorrupt,
        currentTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 12a. Persist DeliveryDelivered sidecar after delivery
 * (internal/app/managed.go:351, hubinbox.go:383-400, hubsend.go:225-231). *)
NoteDeliveryDelivered ==
    /\ callerPc = "post_delivered"
    /\ sidecar' = "delivered"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledDelivered' = TRUE
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes,
        sidecarAttemptedTarget, currentTarget, amqInFlight, amqSpawned,
        amqInbox, amqOutbox, everSettledHubOnly
       >>

(* 12b. DeliveryDelivered sidecar write fails or parent crashes after AMQ
 * delivery: message is in mailbox, sidecar stays attempted/prior. *)
NoteDeliverySidecarFail ==
    /\ callerPc = "post_delivered"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 13. Target rotates between attempts (personal failover p1->p2 or narrator
 * revival narr1->narr2). One-way t1->t2 avoids symmetric toggling. *)
RotateTarget ==
    /\ callerPc = "idle"
    /\ currentTarget = "t1"
    /\ currentTarget' = "t2"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 14. Optional fault: existing sidecar file becomes unreadable or corrupt
 * (readJSON returns sidecarErr != nil; store/hubinbox.go:245,273,
 * hubinbox.go:256, hubsend.go:156). *)
CorruptSidecar ==
    /\ AllowSidecarError
    /\ callerPc = "idle"
    /\ sidecar /= "absent"
    /\ ~sidecarCorrupt
    /\ sidecarCorrupt' = TRUE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, currentTarget, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 15a. Retry sees settled sidecar (DeliveryDelivered or DeliveryHubOnly) ->
 * replays immediately without scanning mailboxes or calling AMQ
 * (internal/app/hubinbox.go:257-259, internal/app/hubsend.go:157-163). *)
RetryReplaySettled ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ (ObservedSidecar = "delivered" \/ (Channel = "narrator" /\ ObservedSidecar = "hub_only"))
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everSettledHubOnly, everSettledDelivered
       >>

(* 15b. Retry mailbox reconciliation step (findDeliveredByToken at hubinbox.go:281,
 * relayedAlready at hubsend.go:170): records observed sidecar, true on-disk
 * sidecar, sidecarErr state, and mailbox scan outcome before deciding. *)
RetryReconcileFound ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ RetryTokenPresent
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "found"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

RetryReconcileUncertain ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "uncertain"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

RetryReconcileCleanNegative ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ ~RetryTokenPresent
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "clean_negative"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 16a. Retry decision: token found in mailbox -> persist DeliveryDelivered and
 * replay without resending (hubinbox.go:272-300, hubsend.go:165-175). *)
RetryRecoverFromMailbox ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "found"
    /\ sidecar' = "delivered"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledDelivered' = TRUE
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes,
        sidecarAttemptedTarget, currentTarget, amqInFlight, amqSpawned,
        amqInbox, amqOutbox, everSettledHubOnly
       >>

(* 16b. Retry decision: mailbox reconciliation returned uncertain = TRUE ->
 * refuse auto-resend (hubinbox.go:301-306, hubsend.go:176-179). *)
RetryRefuseUncertain ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "uncertain"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 16c. Retry decision: clean negative, but observed DeliveryAttempted ->
 * refuse auto-resend (hubinbox.go:311-316, hubsend.go:181-184). *)
RetryRefuseAttempted ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "attempted"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 16d. Retry decision: clean negative, but sidecar read returned sidecarErr != nil
 * / DeliveryUncertain -> fail closed and refuse auto-resend
 * (store/hubinbox.go:248-249, 327-342, hubinbox.go:311-316, hubsend.go:156, 181-184). *)
RetryRefuseSidecarError ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ (retryObsSidecar = "uncertain" \/ retrySidecarCorrupt)
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 16e. Retry decision: clean negative, readable sidecar genuinely absent
 * (sidecarErr == nil, DeliveryPending) -> proceed to live AMQ delivery
 * (hubinbox.go:311-317, hubsend.go:181-186). *)
RetryAllowPendingLive ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "absent"
    /\ ~retrySidecarCorrupt
    /\ callerPc' = "ready_to_attempt"
    /\ callerTarget' = currentTarget
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* 16f. Narrator retry decision: clean negative, readable sidecar genuinely
 * absent, and no live personal agent -> settle Hub-only. *)
RetryAllowPendingHubOnly ==
    /\ Channel = "narrator"
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "absent"
    /\ ~retrySidecarCorrupt
    /\ callerPc' = "ready_hub_only"
    /\ callerTarget' = "none"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everSettledHubOnly,
        everSettledDelivered
       >>

(* Terminal stuttering action so valid end states never fail NoDeadlock. *)
Done ==
    /\ callerPc = "idle"
    /\ inboxEntry /= "none"
    /\ \A t \in Targets : amqInFlight[t] = 0
    /\ UNCHANGED vars

Next ==
    \/ AppendTornCrash
    \/ AppendFirstLive
    \/ AppendFirstHubOnly
    \/ RetryConflictRefused
    \/ NoteNarratorHubOnly
    \/ NoteNarratorHubOnlySidecarFail
    \/ NoteAttemptMark
    \/ NoteAttemptFail
    \/ ParentCrashBeforeAMQ
    \/ SpawnAMQPost
    \/ ParentCrashDuringAMQ
    \/ AMQChildFailClean
    \/ AMQChildDeliverInboxThenFail
    \/ AMQChildDeliverAndSucceed
    \/ \E t \in Targets : OrphanAMQDeliver(t)
    \/ \E t \in Targets : OrphanAMQFail(t)
    \/ PostFailRecover
    \/ PostFailUncertain
    \/ PostFailCleanNegativeClear
    \/ NoteDeliveryDelivered
    \/ NoteDeliverySidecarFail
    \/ RotateTarget
    \/ CorruptSidecar
    \/ RetryReplaySettled
    \/ RetryReconcileFound
    \/ RetryReconcileUncertain
    \/ RetryReconcileCleanNegative
    \/ RetryRecoverFromMailbox
    \/ RetryRefuseUncertain
    \/ RetryRefuseAttempted
    \/ RetryRefuseSidecarError
    \/ RetryAllowPendingLive
    \/ RetryAllowPendingHubOnly
    \/ Done

Spec == Init /\ [][Next]_vars

(* ============================ INVARIANTS ============================ *)

TypeOK ==
    /\ tornTail \in BOOLEAN
    /\ inboxEntry \in {"none"} \cup Requests
    /\ accepted \in BOOLEAN
    /\ acceptedHashes \subseteq Requests
    /\ sidecar \in SidecarStates
    /\ sidecarAttemptedTarget \in {"none"} \cup Targets
    /\ sidecarCorrupt \in BOOLEAN
    /\ currentTarget \in Targets
    /\ callerPc \in CallerPcs
    /\ callerTarget \in {"none"} \cup Targets
    /\ reconcileOutcome \in ReconcileOutcomes
    /\ retryObsSidecar \in {"none", "absent", "attempted", "uncertain"}
    /\ retryTrueSidecar \in {"none"} \cup SidecarStates
    /\ retrySidecarCorrupt \in BOOLEAN
    /\ attemptIsRetry \in BOOLEAN
    /\ amqInFlight \in [Targets -> 0..2]
    /\ amqSpawned \in 0..2
    /\ amqInbox \in [Targets -> 0..2]
    /\ amqOutbox \in 0..2
    /\ everSettledHubOnly \in BOOLEAN
    /\ everSettledDelivered \in BOOLEAN

(* Invariant 1: No silent drop on accepted write.
 * Once AppendHubInbox syncs an entry and returns accepted, it stays durable in
 * inbox.jsonl across torn-line crashes, repairs, retries, and AMQ failures. *)
NoSilentDropOnAcceptedWrite ==
    accepted => inboxEntry /= "none"

(* Invariant 2: Unique RequestHash per (Hub, Epic, opID) / (Hub, opID).
 * At most one normalized request hash is ever accepted for an op-id scope, and
 * the durable inbox entry never mutates to another request. *)
UniqueRequestHashPerOpScope ==
    /\ Cardinality(acceptedHashes) <= 1
    /\ (inboxEntry /= "none" => acceptedHashes = {inboxEntry})

(* Invariant 3a: Direct guard against unauthorized auto-resend (independent of
 * copy counts). An automatic retry may enter the AMQ send path only after a
 * clean-negative reconciliation of a genuinely absent, readable sidecar — never
 * after an uncertain mailbox scan, an unresolved DeliveryAttempted sidecar, a
 * settled sidecar, or an unreadable/corrupt sidecar error. *)
NoAutoResendWhenAttemptedOrUncertain ==
    callerPc \in {"ready_to_attempt", "attempt_marked", "amq_running"} =>
        /\ reconcileOutcome /= "uncertain"
        /\ (attemptIsRetry =>
                /\ reconcileOutcome = "clean_negative"
                /\ retryTrueSidecar = "absent"
                /\ ~retrySidecarCorrupt)

(* Invariant 3b: No duplicate AMQ delivery or concurrent AMQ children under
 * --op-id. Legitimate retry after a clean AMQ exit + clean-negative
 * ClearHubInboxAttempt may spawn a fresh attempt when in-flight = 0 and
 * delivered = 0, but never concurrently with an orphan child or after delivery. *)
NoDuplicateAMQDelivery ==
    /\ amqInFlight["t1"] + amqInFlight["t2"] + amqInbox["t1"] + amqInbox["t2"] <= 1
    /\ amqOutbox <= 1

(* Invariant 4: Settled DeliveryHubOnly never later sends or delivers via AMQ. *)
SettledHubOnlyNeverSendsAMQ ==
    everSettledHubOnly => (amqInFlight["t1"] + amqInFlight["t2"] + amqInbox["t1"] + amqInbox["t2"] = 0)

(* Invariant 5: Every AMQ.Post spawn (including retries after a clean failure)
 * is guarded by a freshly persisted, readable DeliveryAttempted sidecar whose
 * AttemptedTo matches the caller's target (managed.go:272-288, hubsend.go:181-204). *)
AttemptMarkerPrecedesAMQ ==
    callerPc \in {"attempt_marked", "amq_running"} =>
        /\ sidecar = "attempted"
        /\ ~sidecarCorrupt
        /\ sidecarAttemptedTarget = callerTarget

=============================================================================
