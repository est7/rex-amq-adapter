# Formal Verification Findings: Hub Inbox, Relay & Personal Failover

Verified against commit `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.

All findings below were discovered by TLC on true-to-code models and reproduced with `-race` directly against the Go codebase at `f7382c15` in an isolated scratch checkout (no production `.go` files were modified).

## Summary

| ID | Property Violated | Model / Config | Status on `f7382c15` |
| --- | --- | --- | --- |
| **F1** | `EventualPersonalFailover` (liveness) | `PersonalFailover.tla` / `PersonalFailover.cfg` | **FAIL** (real concurrency race) |
| **F2a** | `NoAutoResendWhenAttemptedOrUncertain`, `SettledHubOnlyNeverSendsAMQ`, & `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelaySidecarFault.cfg` | **FAIL** (sidecar error ignored on narrator retry) |
| **F2b** | `NoAutoResendWhenAttemptedOrUncertain` & `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelayOperatorSidecarFault.cfg` | **FAIL** (sidecar error discarded on operator retry) |

Properties that **PASS** on `f7382c15`:
- `NoSilentDropOnAcceptedWrite`: accepted writes in `inbox.jsonl` survive torn-line crashes, repairs, and AMQ failures (`HubInboxRelay.cfg`, `HubInboxRelayOperator.cfg`).
- `UniqueRequestHashPerOpScope`: at most one immutable normalized request is accepted per `(Hub, Epic, opID)` or `(Hub, "operator", opID)` (`HubInboxRelay.cfg`, `HubInboxRelayOperator.cfg`).
- `AttemptMarkerPrecedesAMQ`: every `AMQ.Post` spawn (including retries after a clean failure) is guarded by a freshly persisted, readable `DeliveryAttempted` sidecar matching the caller's target.
- `NoAutoResendWhenAttemptedOrUncertain`, `NoDuplicateAMQDelivery`, and `SettledHubOnlyNeverSendsAMQ` **under intact atomic sidecars** (`AllowSidecarError = FALSE`): crashes before AMQ, parent SIGKILL with orphan AMQ child running, inbox-only partial AMQ writes, failed `DeliveryDelivered` sidecar writes, target rotation, and transient mailbox read errors (`uncertain`) never cause unauthorized auto-resend or duplicate AMQ delivery (`HubInboxRelay.cfg`: 334 states; `HubInboxRelayOperator.cfg`: 164 states).
- `HubInboxAlwaysVisible`, `RefusedNeverKeepsOrDelivers`, `NoSilentAmqDrop`, and `AdoptSweepRespectsHandleLock`: every completed Hub-linked narrator send stays visible in the Hub inbox (`ReadHubInbox`) regardless of personal departures, a pre-append `admits` refusal keeps and delivers nothing, and a re-adopted personal agent's `redeliverPending` sweep waits for `LockHandle(p)` whenever a superseded `finishDeparture` holds it (`PersonalFailover.cfg`: 4,826 states).

---

## F1: Mid-delivery personal departure strands AMQ mail with no failover to an already-live Hub peer

**Property violated:** `EventualPersonalFailover` in `formal/hub-inbox/PersonalFailover.tla` (`PersonalFailover.cfg`).

**Code locations:**
- `internal/app/route.go:213-272` (`routeNarratorMail`), `361-452` (`redeliverFrom`, `redeliverOne`), `458-481` (`redeliverPending`)
- `internal/app/managed.go:185-190, 207-209, 242, 286-318, 350-355, 462-478` (`managed.post`, `repairWakers`)
- `internal/app/gateway.go:46-55, 277-357` (`gatewayEndpoint`, `admits`, `Env.post`, `checkedRecipients`)
- `internal/core/hub.go:43-45` (`LinkMatchesPersonal`)
- `internal/app/lifecycle.go:161-193, 262-300, 397-411` (`park`, `finishDeparture`, `collectOne`)
- `internal/app/adopt.go:509-519` (`Adopt` -> `redeliverPending`)

**TLC / `/statechart` counterexample (11 steps, exact trace from `PersonalFailover.cfg`):**
1. Starting from `p1` departed and `p2` live, `p1` publishes a new live lease under `LockLifecycle` (`AdoptPersonal(p1)`, `adopt.go:443`) and enters `provisioning` (`adoptSweep[p1] = "provisioning"`), making both `p1` and `p2` live.
2. Narrator calls `routeNarratorMail` (`route.go:249`); preferred personal agent `p1` (`l.Personal`) is live, so `o.To = [p1]`.
3. Pre-append `admits(o)` (`managed.go:207`) passes (`p1` is live).
4. Narrator runs `keepNarratorMail` -> `AppendHubInbox` (`managed.go:242`, `store/hubinbox.go:125`), durably persisting entry `#1` to `inbox.jsonl`.
5. Narrator calls `Env.post` (`managed.go:288`), passing `checkedRecipients` (`gateway.go:328`) and starting `AMQ.Post` to `p1`.
6. Mid-delivery, `p1` departs (`park` -> `releaseBound`, `lifecycle.go:161-193`), entering `departing` (`Unfinished = true`).
7. `p1`'s adoption runs `provisionHeld` under `LockHandle(p1)` (`adopt.go:488, 530`) and `finishAdoption` under `LockLifecycle` (`adopt.go:509, 613`), sees `p1`'s lease is no longer live (`stillCommitted` fails), and aborts without running `redeliverPending` (`AdoptProvision(p1)` -> `adoptSweep[p1] = "none"`).
8. `finishDeparture(p1)` acquires `LockHandle(p1)` (`lifecycle.go:263`) and snapshots `amq.Unread(root, p1)` (`FinishDepScan(p1)`, `route.go:366`), finds no unread message yet, and advances to `Store.FinishDeparture(p1)`.
9. `AMQ.Post` (`gateway.go:338`) writes `msg1` into `p1`'s `inbox/new/`.
10. `managed.post` calls `repairWakers(ctx, [p1])` (`managed.go:317, 462-478`), sees `!rec.Live()` at `managed.go:471` and skips it, then records `DeliveryDelivered{MsgID: msg1, RoutedTo: p1}` (`managed.go:351`) and exits 0.
11. `finishDeparture(p1)` checks `sameDeparture` under `LockLifecycle`, calls `Store.FinishDeparture(p1)` (`lifecycle.go:291-299`, clearing `Unfinished = false`), and releases `LockHandle(p1)`. System stutters forever: `msg1` sits unread in departed `p1`'s mailbox with `Store.Redelivered(msg1) == false`, while `p2` is live in the same Hub with an empty inbox. *(Multi-worker `check.sh` may interleave `PersonalDepart(p1)` earlier, immediately after `RouteNarratorMail`, with the same `p1` adoption abort and stranded end state.)*

**Separate direct Go witness (both peers already live, no adoption needed):**
Even when `p1` (`claude-02`) and `p2` (`claude-03`) are both already live before the send starts, `p1` can pass `routeNarratorMail` (`route.go:249`), pre-append `admits(o)` (`managed.go:207`), `AppendHubInbox` (`managed.go:242`), and `Env.post`'s `checkedRecipients` (`gateway.go:328`), then depart and finish `park` -> `finishDeparture` (`redeliverFrom` sees empty inbox, `Store.FinishDeparture` clears `Unfinished = false`) immediately before `AMQ.Post` (`gateway.go:338`) writes `p1`'s inbox. This applies to *any* live personal target (preferred or non-preferred peer).

**Harm:**
- Already-live personal peer `p2` never receives `msg1` or a doorbell notice: `Collect` (`lifecycle.go:402`) skips `p1` because `Unfinished` is already `false`, `redeliverPending` (`adopt.go:518`) runs only when a *new* personal agent is adopted, narrator `--op-id` retries see `DeliveryDelivered` and replay `routed_to: p1`, and after `ReserveFor` (7 days) `forgetIfOver` deletes `p1`'s identity so even future adoptions cannot discover it.
- On a Hub link, the entry remains readable only if the Operator manually polls `hub inbox`. On a session-keyed link (`l.Hub == ""`), there is no Hub inbox fallback at all.
- The same race window exists inside `redeliverOne` (`route.go:418-451`) when a failover target departs mid-`Env.post` while another personal agent is live.

**Go reproduction (verified with `go test -race` against `f7382c15`):**
- `TestProbeS1_MidDeliveryPersonalDepartureStrandsMessage` (already-live-peer Go witness): parked `claude-02` immediately before `AMQ.Post` wrote its inbox, then ran `e.Collect(ctx)`. Result: `managedSend` exited 0 with `routed_to: claude-02`, `claude-02` had `live=false unfinished=false unread=[msg1]`, live most-recent `claude-03` had `unread=[]`, and `Store.Redelivered(msg1) == false`.
- `TestProbeS1_RedeliveryDuringDepartureInterleaves` (split-step `redeliverOne` witness): confirmed `claude-03` can park and finish its own departure while `claude-02`'s `redeliverOne` is in `AMQ.Post` with `claude-02` still `unfinished=true` and `Redelivered(orig)=false`.
- `TestProbeS1_PreAppendGatewayRefusesDepartedPeer` (`admits`-before-append witness): confirmed a non-preferred Hub peer (`claude-03`) departing between `routeNarratorMail` and pre-append `admits` returns `ErrRefused` with `hub_len=0`.

**Suggested fix direction (reserved for est9):**
After `e.post` delivers (`sent.ID != ""`) in `managed.post` (and `redeliverOne`), inspect each personal recipient: if `!rec.Live()`, invoke `e.redeliverFrom(ctx, rec)` so mid-delivery departures fail over immediately to the Hub's live personal agent.

---

## F2a: Unreadable or corrupt delivery sidecar bypasses fail-closed guard on narrator `--op-id` retry

**Properties violated:** `NoAutoResendWhenAttemptedOrUncertain` (5 steps), `SettledHubOnlyNeverSendsAMQ` (7 steps), and `NoDuplicateAMQDelivery` (9 steps) in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelaySidecarFault.cfg`).

**Code locations:**
- `internal/store/hubinbox.go:244-279` (`Store.HubInbox`)
- `internal/app/hubinbox.go:256-307` (`narratorRetry`)

**Counterexamples (from TLC / `/statechart`):**

*Path 1 (`NoAutoResendWhenAttemptedOrUncertain` at step 5 -> `SettledHubOnlyNeverSendsAMQ` at step 7):*
1. Narrator sends with `--op-id` while no personal agent is live; `AppendHubInbox` keeps the entry.
2. `noteNarratorDelivery` records `DeliveryHubOnly` sidecar.
3. Sidecar file becomes unreadable or corrupt (`readJSON` returns `sidecarErr != nil`).
4. Narrator retries with the same `--op-id` after a personal agent is online: `Store.HubInbox` (`store/hubinbox.go:278`) downgrades the unreadable sidecar to `DeliveryPending`, `narratorRetry` (`hubinbox.go:256`) gets `sidecarErr != nil`, and `findDeliveredByToken` finds no AMQ message (`uncertain = false`).
5. `hubinbox.go:301` checks `if uncertain || x.DeliveryState == store.DeliveryAttempted` without checking `sidecarErr != nil`, so `narratorRetry` returns ready-to-deliver (`NoAutoResendWhenAttemptedOrUncertain` violated).
6. `managed.post` writes a fresh `DeliveryAttempted` sidecar.
7. `managed.post` spawns `AMQ.Post`, sending an already-settled `DeliveryHubOnly` entry to AMQ (`SettledHubOnlyNeverSendsAMQ` violated).

*Path 2 (`NoDuplicateAMQDelivery`, 9 steps):*
1. Narrator keeps entry, writes `DeliveryAttempted`, spawns `AMQ.Post`, and is SIGKILLed while the orphan AMQ child is still running (mailbox still empty).
2. Sidecar becomes unreadable or corrupt (`sidecarErr != nil`).
3. Narrator retries with the same `--op-id`: `Store.HubInbox` maps the unreadable sidecar to `DeliveryPending`, `findDeliveredByToken` returns `found = false, uncertain = false`, and `hubinbox.go:301` omits `sidecarErr != nil`.
4. `managed.post` writes a fresh `DeliveryAttempted` and spawns a second `AMQ.Post` while the orphan AMQ child is still in flight -> duplicate AMQ delivery.

**Harm:**
The code explicitly anticipates unreadable/corrupt sidecars (`store/hubinbox.go:273`, `hubinbox.go:266`), yet fails open instead of failing closed whenever `findDeliveredByToken` finds no message yet. An orphan AMQ child in flight produces two AMQ messages in the recipient inbox, and an already-settled `DeliveryHubOnly` entry is unexpectedly sent over AMQ when a personal agent later joins.

**Go reproductions (verified with `go test -race` against `f7382c15`):**
- `TestProbeS1_CorruptAttemptedSidecarOrphanChildDuplicates`: spawned a gated orphan AMQ child, corrupted the `DeliveryAttempted` sidecar with `{corrupt`, retried `managedSend` with the same `--op-id`, then released the orphan child. Result: `claude-02` received **2 duplicate unread AMQ messages**.
- `TestProbeS1_CorruptHubOnlySidecarSendsToAMQ`: settled a real Hub-only send with no live personal agents (`routed_to: hub`), brought `claude-04` online, corrupted the `DeliveryHubOnly` sidecar with `{corrupt`, and retried with the same `--op-id`. Result: `managedSend` delivered **1 unexpected AMQ message** to `claude-04`.

**Suggested fix direction (reserved for est9):**
In `narratorRetry` (`internal/app/hubinbox.go:301`), fail closed when `sidecarErr != nil` (`if uncertain || sidecarErr != nil || x.DeliveryState == store.DeliveryAttempted`), and treat structurally invalid sidecars (`store/hubinbox.go:272-276`) as uncertain rather than clean `DeliveryPending`.

---

## F2b: Discarded sidecar read error bypasses fail-closed guard on Operator `SendToNarrator --op-id` retry

**Properties violated:** `NoAutoResendWhenAttemptedOrUncertain` (6 steps) and `NoDuplicateAMQDelivery` (9 steps) in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelayOperatorSidecarFault.cfg`).

**Code locations:**
- `internal/app/hubsend.go:156-179` (`SendToNarrator`)

**Counterexamples (from TLC / `/statechart`):**

*Path 1 (`NoAutoResendWhenAttemptedOrUncertain`, 6 steps):*
1. Operator runs `SendToNarrator --op-id`, keeps entry in Hub inbox, writes `DeliveryAttempted{AttemptedTo: [narr1]}`, and crashes before `AMQ.Post`.
2. Sidecar becomes unreadable or corrupt (`sidecarErr != nil`).
3. On retry, `hubsend.go:156` executes `d, hasSidecar, _ := e.Store.HubInboxDelivery(...)`, discarding `sidecarErr`; `relayedAlready` returns `ok = false, uncertain = false` and `hubsend.go:176` evaluates to `false`, proceeding to `ready_to_attempt` past an unresolved corrupt sidecar.

*Path 2 (`NoDuplicateAMQDelivery`, 9 steps):*
1. Operator runs `SendToNarrator --op-id`, keeps entry in Hub inbox, writes `DeliveryAttempted{AttemptedTo: [narr1]}`, spawns `AMQ.Post`, and is SIGKILLed while the orphan AMQ child is still running (or after `narr1` received the relay and the Epic was later revived with narrator `narr2`).
2. Sidecar becomes unreadable or corrupt (`sidecarErr != nil`).
3. On retry, `hubsend.go:156` discards `sidecarErr`, `hasSidecar` is `false`, and `d.AttemptedTo` is empty (`relayedAlready` scans only the current narrator, missing `narr1` after narrator rotation).
4. `SendToNarrator` writes a new `DeliveryAttempted` and spawns a second `AMQ.Post` relay -> duplicate `OpOperatorRelay` delivery.

**Harm:**
Duplicate `OpOperatorRelay` messages can be delivered to an Epic's narrator after an orphan crash or narrator rotation when the sidecar fails to read.

**Go reproduction (verified with `go test -race` against `f7382c15`):**
- `TestProbeS1_CorruptOperatorSidecarOrphanChildDuplicates`: spawned a gated orphan relay AMQ child, corrupted the `DeliveryAttempted` sidecar with `{corrupt`, retried `SendToNarrator` with the same `--op-id`, then released the orphan child. Result: `agy-05` received **2 duplicate unread relay messages**.

**Suggested fix direction (reserved for est9):**
In `SendToNarrator` (`internal/app/hubsend.go:156, 176`), capture `sidecarErr` and return `FailedPrecondition` (`relay_delivery_pending`) whenever `sidecarErr != nil` and `relayedAlready` does not confirm delivery.
