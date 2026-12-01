--------------------------- MODULE HubInboxRelay ---------------------------
(*
 * TLA+ specification of the rex-amq-adapter Hub <-> Epic durable inbox and
 * --op-id crash-recovery protocol for both narrator-to-personal mail and
 * Operator-to-narrator relay.
 *
 * Sync commit: f7382c1505acc9a7f3ee5de73959371fe91d3a10
 *
 * Covered source files and functions:
 *   - internal/store/hubinbox.go:
 *       AppendHubInbox, LockHubInboxOp, HubInbox, HubInboxDelivery,
 *       PutHubInboxDelivery, ClearHubInboxAttempt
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
 *     serialization, DeliveryAttempted pre-spawn markers, parent SIGKILL leaving
 *     orphan AMQ child processes, partial AMQ writes (inbox without outbox),
 *     transient mailbox read errors (uncertain reconciliation), and optionally
 *     unreadable/corrupt sidecar reads (AllowSidecarError = TRUE).
 *   - Bounds amqSpawned <= 2 so a single duplicate resend is observable while
 *     keeping the state space finite.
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
CallerPcs == {
    "idle",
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
    amqInFlight,            \* [Targets -> 0..2]: live or orphan AMQ child processes
    amqSpawned,             \* 0..2: total AMQ.Post invocations for this opID
    amqInbox,               \* [Targets -> 0..2]: messages written to target's AMQ mailbox
    amqOutbox,              \* 0..2: messages written to narrator sender's BoxSent
    everMarkedAttempt,      \* BOOLEAN: DeliveryAttempted persisted before AMQ spawn
    everSettledHubOnly,     \* BOOLEAN: entry settled as DeliveryHubOnly
    everSettledDelivered    \* BOOLEAN: entry settled as DeliveryDelivered

vars == <<
    tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
    sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
    callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
    everMarkedAttempt, everSettledHubOnly, everSettledDelivered
>>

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
    /\ amqInFlight = [t \in Targets |-> 0]
    /\ amqSpawned = 0
    /\ amqInbox = [t \in Targets |-> 0]
    /\ amqOutbox = 0
    /\ everMarkedAttempt = FALSE
    /\ everSettledHubOnly = FALSE
    /\ everSettledDelivered = FALSE

(* Helper: what Store.HubInbox / Store.HubInboxDelivery observe on read.
 * Maps to internal/store/hubinbox.go:245-279 and internal/app/hubsend.go:156:
 * when readJSON fails (sidecarCorrupt), Store.HubInbox sets DeliveryPending
 * and HubInboxDelivery returns zero value + err. *)
ObservedSidecar ==
    IF sidecarCorrupt THEN "absent" ELSE sidecar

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
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        sidecar, sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        sidecar, sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 3. Conflicting retry (different RequestHash / payload or caller) refused
 * with fault.Conflict "op_id_reused"
 * (internal/app/hubinbox.go:249-255, internal/app/hubsend.go:148-150). *)
RetryConflictRefused ==
    /\ callerPc = "idle"
    /\ inboxEntry /= "none"
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledDelivered
       >>

(* 4b. Sidecar write fails or parent crashes before DeliveryHubOnly is persisted
 * (internal/app/hubinbox.go:398-400): entry stays in inbox as DeliveryPending. *)
NoteNarratorHubOnlySidecarFail ==
    /\ Channel = "narrator"
    /\ callerPc = "ready_hub_only"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 5a. Persist DeliveryAttempted before spawning AMQ
 * (internal/app/managed.go:275, hubinbox.go:338-348, hubsend.go:181-184). *)
NoteAttemptMark ==
    /\ callerPc = "ready_to_attempt"
    /\ sidecar' = "attempted"
    /\ sidecarAttemptedTarget' = callerTarget
    /\ sidecarCorrupt' = FALSE
    /\ everMarkedAttempt' = TRUE
    /\ callerPc' = "attempt_marked"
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 6. Parent crashes before spawning AMQ (releasing LockHubInboxOp). *)
ParentCrashBeforeAMQ ==
    /\ callerPc \in {"ready_to_attempt", "attempt_marked"}
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInbox, amqOutbox, everMarkedAttempt, everSettledHubOnly,
        everSettledDelivered
       >>

(* 8. Adapter parent receives SIGKILL while AMQ child is still running:
 * kernel releases LockHubInboxOp; orphan AMQ child stays in amqInFlight. *)
ParentCrashDuringAMQ ==
    /\ callerPc = "amq_running"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 9a. AMQ child exits with error before writing any mailbox. *)
AMQChildFailClean ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ callerPc' = "post_failed_reconcile"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, amqOutbox, everMarkedAttempt, everSettledHubOnly,
        everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, everMarkedAttempt, everSettledHubOnly,
        everSettledDelivered
       >>

(* 10a. Orphan AMQ child (from a killed parent) delivers to target inbox. *)
OrphanAMQDeliver(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInbox[t] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
       >>

(* 10b. Orphan AMQ child exits cleanly without delivering. *)
OrphanAMQFail(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
       >>

(* 11a. Post-error reconciliation finds delivered copy in mailbox
 * (internal/app/managed.go:290-292, internal/app/hubsend.go:207-211). *)
PostFailRecover ==
    /\ callerPc = "post_failed_reconcile"
    /\ (amqInbox[callerTarget] > 0 \/ (Channel = "narrator" /\ amqOutbox > 0))
    /\ callerPc' = "post_delivered"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
       >>

(* 11b. Post-error reconciliation sees mailbox read error (uncertain = TRUE):
 * keeps DeliveryAttempted intact on disk
 * (internal/app/managed.go:293-294, internal/app/hubsend.go:213-215). *)
PostFailUncertain ==
    /\ callerPc = "post_failed_reconcile"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecarCorrupt,
        currentTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes,
        sidecarAttemptedTarget, currentTarget, amqInFlight, amqSpawned,
        amqInbox, amqOutbox, everMarkedAttempt, everSettledHubOnly
       >>

(* 12b. DeliveryDelivered sidecar write fails or parent crashes after AMQ
 * delivery: message is in mailbox, sidecar stays attempted/prior. *)
NoteDeliverySidecarFail ==
    /\ callerPc = "post_delivered"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
       >>

(* 13. Target rotates between attempts (personal failover p1->p2 or narrator
 * revival narr1->narr2). One-way t1->t2 avoids symmetric toggling. *)
RotateTarget ==
    /\ callerPc = "idle"
    /\ currentTarget = "t1"
    /\ currentTarget' = "t2"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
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
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, currentTarget, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox, everMarkedAttempt,
        everSettledHubOnly, everSettledDelivered
       >>

(* 15a. Retry sees settled sidecar (DeliveryDelivered or DeliveryHubOnly) ->
 * replays without calling AMQ
 * (internal/app/hubinbox.go:257-259, internal/app/hubsend.go:157-163). *)
RetryReplaySettled ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ (ObservedSidecar = "delivered" \/ (Channel = "narrator" /\ ObservedSidecar = "hub_only"))
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 15b. Retry reconciles unsettled entry and finds delivered copy in mailbox ->
 * persists DeliveryDelivered and replays without resending
 * (internal/app/hubinbox.go:272-300, internal/app/hubsend.go:165-175). *)
RetryRecoverFromMailbox ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted"}
    /\ RetryTokenPresent
    /\ sidecar' = "delivered"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledDelivered' = TRUE
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecarAttemptedTarget,
        currentTarget, callerPc, callerTarget, amqInFlight, amqSpawned,
        amqInbox, amqOutbox, everMarkedAttempt, everSettledHubOnly
       >>

(* 15c1. Retry refuses auto-resend because DeliveryAttempted is unresolved
 * (internal/app/hubinbox.go:301-306, internal/app/hubsend.go:176-179). *)
RetryRefuseAttempted ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar = "attempted"
    /\ ~RetryTokenPresent
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 15c2. Retry refuses auto-resend because mailbox reconciliation returned
 * uncertain = TRUE (transient mailbox read failure). *)
RetryRefuseUncertain ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted"}
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 15d. Retry proceeds to live delivery when ObservedSidecar = "absent" and
 * mailbox reconciliation returns clean negative (!found && !uncertain).
 * TRUE TO CODE: neither hubinbox.go:301 nor hubsend.go:176 checks sidecarErr != nil,
 * so when sidecarCorrupt = TRUE, ObservedSidecar = "absent" allows a resend! *)
RetryAllowPendingLive ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar = "absent"
    /\ ~RetryTokenPresent
    /\ tornTail' = IF Channel = "operator" THEN FALSE ELSE tornTail
    /\ callerPc' = "ready_to_attempt"
    /\ callerTarget' = currentTarget
    /\ UNCHANGED <<
        inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
       >>

(* 15e. Narrator retry proceeds to Hub-only settle when ObservedSidecar = "absent",
 * clean negative, and no personal agent is live. *)
RetryAllowPendingHubOnly ==
    /\ Channel = "narrator"
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar = "absent"
    /\ ~RetryTokenPresent
    /\ callerPc' = "ready_hub_only"
    /\ callerTarget' = "none"
    /\ UNCHANGED <<
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, amqOutbox,
        everMarkedAttempt, everSettledHubOnly, everSettledDelivered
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
    \/ RetryRecoverFromMailbox
    \/ RetryRefuseAttempted
    \/ RetryRefuseUncertain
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
    /\ amqInFlight \in [Targets -> 0..2]
    /\ amqSpawned \in 0..2
    /\ amqInbox \in [Targets -> 0..2]
    /\ amqOutbox \in 0..2
    /\ everMarkedAttempt \in BOOLEAN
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

(* Invariant 3: No duplicate auto-resend / AMQ delivery under --op-id.
 * Legitimate retry after a clean AMQ exit + clean-negative ClearHubInboxAttempt
 * may spawn a fresh attempt (when in-flight = 0 and delivered = 0), but neither
 * an unresolved DeliveryAttempted (including an orphan AMQ child), nor
 * uncertain mailbox reconciliation, nor narrator/target rotation, nor a
 * corrupt/unreadable sidecar may allow concurrent AMQ children or a second
 * delivery after one has already landed. *)
NoDuplicateAMQDelivery ==
    /\ amqInFlight["t1"] + amqInFlight["t2"] + amqInbox["t1"] + amqInbox["t2"] <= 1
    /\ amqOutbox <= 1

(* Invariant 4: Settled DeliveryHubOnly never later sends or delivers via AMQ. *)
SettledHubOnlyNeverSendsAMQ ==
    everSettledHubOnly => (amqInFlight["t1"] + amqInFlight["t2"] + amqInbox["t1"] + amqInbox["t2"] = 0)

(* Invariant 5: DeliveryAttempted marker always precedes AMQ.Post for --op-id. *)
AttemptMarkerPrecedesAMQ ==
    amqSpawned > 0 => everMarkedAttempt

=============================================================================
