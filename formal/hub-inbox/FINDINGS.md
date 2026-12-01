# Formal Verification Findings: Hub Inbox, Relay & Personal Failover

Verified against commit `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.

All findings below were discovered by TLC on true-to-code models and reproduced directly against the Go codebase at `f7382c15` in an isolated scratch checkout (no production `.go` files were modified).

## Summary

| ID | Property Violated | Model / Config | Status on `f7382c15` |
| --- | --- | --- | --- |
| **F1** | `EventualPersonalFailover` (liveness) | `PersonalFailover.tla` / `PersonalFailover.cfg` | **FAIL** (real concurrency race) |
| **F2a** | `SettledHubOnlyNeverSendsAMQ` & `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelaySidecarFault.cfg` | **FAIL** (sidecar error ignored on narrator retry) |
| **F2b** | `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelayOperatorSidecarFault.cfg` | **FAIL** (sidecar error discarded on operator retry) |

Properties that **PASS** on `f7382c15`:
- `NoSilentDropOnAcceptedWrite`: accepted writes in `inbox.jsonl` survive torn-line crashes, repairs, and AMQ failures (`HubInboxRelay.cfg`, `HubInboxRelayOperator.cfg`).
- `UniqueRequestHashPerOpScope`: at most one immutable normalized request is accepted per `(Hub, Epic, opID)` or `(Hub, "operator", opID)` (`HubInboxRelay.cfg`, `HubInboxRelayOperator.cfg`).
- `AttemptMarkerPrecedesAMQ`: `DeliveryAttempted` is persisted before `AMQ.Post` spawns on `--op-id` sends.
- `NoDuplicateAMQDelivery` and `SettledHubOnlyNeverSendsAMQ` **under intact atomic sidecars** (`AllowSidecarError = FALSE`): crashes before AMQ, parent SIGKILL with orphan AMQ child running, inbox-only partial AMQ writes, failed `DeliveryDelivered` sidecar writes, target rotation, and transient mailbox read errors (`uncertain`) never cause duplicate AMQ delivery (`HubInboxRelay.cfg`: 182 states; `HubInboxRelayOperator.cfg`: 98 states).
- `HubInboxAlwaysVisible` and `NoSilentAmqDrop`: every completed Hub-linked narrator send stays visible in the Hub inbox (`ReadHubInbox`) regardless of personal departures (`PersonalFailover.cfg`).

---

## F1: Mid-delivery personal departure strands AMQ mail with no failover to an already-live Hub peer

**Property violated:** `EventualPersonalFailover` in `formal/hub-inbox/PersonalFailover.tla` (`PersonalFailover.cfg`).

**Code locations:**
- `internal/app/route.go:213-272` (`routeNarratorMail`)
- `internal/app/managed.go:185-190, 286-318, 350-355, 462-478` (`managed.post`, `repairWakers`)
- `internal/app/gateway.go:46-55, 290-357` (`gatewayEndpoint`, `Env.post`, `checkedRecipients`)
- `internal/core/hub.go:43-45` (`LinkMatchesPersonal`)
- `internal/app/lifecycle.go:161-193, 262-300, 397-411` (`park`, `finishDeparture`, `collectOne`)
- `internal/app/adopt.go:516-519` (`Adopt` -> `redeliverPending`)

**Counterexample (8 steps from TLC / `/statechart`):**
1. Narrator calls `routeNarratorMail` (`route.go:249`); preferred personal agent `p1` (`l.Personal`) is live, so `o.To = [p1]`.
2. `p1` departs (`park` -> `releaseBound`, `lifecycle.go:161-193`), while peer `p2` is live in the same Hub.
3. `finishDeparture(p1)` (`lifecycle.go:262-300`) runs `redeliverFrom(ctx, p1)` (`route.go:361`), sees `amq.Unread(root, p1)` is empty because narrator's `AMQ.Post` has not written `p1`'s inbox yet, and calls `Store.FinishDeparture(p1)` (`lifecycle.go:299`, clearing `Unfinished = false`).
4. Narrator's `managed.post` writes Hub inbox (`AppendHubInbox`), passes `admits(o)` and `Env.post`'s `checkedRecipients` (for `l.Personal`, `LinkMatchesPersonal` at `core/hub.go:44` matches `p1`'s session even after `!p1.Live()`; for any Hub peer `p`, the same race also occurs whenever `p` departs after `checkedRecipients` at `gateway.go:328` and before `AMQ.Post` at `gateway.go:338` writes `inbox/new`).
5. `AMQ.Post` writes `msg1` into departed `p1`'s `inbox/new/` and returns `sent.ID = msg1`.
6. `managed.post` calls `repairWakers(ctx, [p1])` (`managed.go:317, 462-478`), reads `p1`, sees `!rec.Live()` at `managed.go:471`, and skips it without calling `redeliverFrom`.
7. `managed.post` calls `noteNarratorDelivery` (`managed.go:351`) recording `DeliveryDelivered{MsgID: msg1, RoutedTo: p1}` and exits 0.
8. System stutters forever: `msg1` sits unread in departed `p1`'s mailbox with `Store.Redelivered(msg1) == false`, while `p2` is live in the same Hub and has an empty inbox.

**Harm:**
- Already-live personal peer `p2` never receives `msg1` or a doorbell notice: `Collect` (`lifecycle.go:402`) skips `p1` because `Unfinished` is already `false`, `redeliverPending` (`adopt.go:518`) runs only when a *new* personal agent is adopted, narrator `--op-id` retries see `DeliveryDelivered` and replay `routed_to: p1`, and after `ReserveFor` (7 days) `forgetIfOver` deletes `p1`'s identity so even future adoptions cannot discover it.
- On a Hub link, the entry remains readable only if the Operator manually polls `hub inbox`. On a session-keyed link (`l.Hub == ""`), there is no Hub inbox fallback at all.
- The same race window exists inside `redeliverOne` (`route.go:418-451`) if failover target `p2` departs mid-`Env.post` while a third personal agent is live.

**Go reproduction (verified against `f7382c15`):**
Replayed in scratch `TestProbeS1_MidDeliveryPersonalDepartureStrandsMessage` using a `departDuringPost` wrapper that invokes `e.park(ctx, claude-02, DepartSessionEnd)` immediately before `AMQ.Post` writes `claude-02`'s inbox, followed by `e.Collect(ctx)`. Result: `managedSend` returned exit 0 with `routed_to: claude-02`, `claude-02` had `live=false unfinished=false unread=[msg1]`, live most-recent `claude-03` had `unread=[]`, and `Store.Redelivered(msg1) == false`.

**Suggested fix direction (reserved for est9):**
After `e.post` delivers (`sent.ID != ""`) in `managed.post` (and `redeliverOne`), inspect each personal recipient: if `!rec.Live()`, invoke `e.redeliverFrom(ctx, rec)` so mid-delivery departures fail over immediately to the Hub's live personal agent.

---

## F2a: Unreadable or corrupt delivery sidecar bypasses fail-closed guard on narrator `--op-id` retry

**Properties violated:** `SettledHubOnlyNeverSendsAMQ` (6 steps) and `NoDuplicateAMQDelivery` (8 steps) in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelaySidecarFault.cfg`).

**Code locations:**
- `internal/store/hubinbox.go:244-279` (`Store.HubInbox`)
- `internal/app/hubinbox.go:256-307` (`narratorRetry`)

**Counterexamples (from TLC / `/statechart`):**

*Path 1 (`SettledHubOnlyNeverSendsAMQ`, 6 steps):*
1. Narrator sends with `--op-id` while no personal agent is live; `AppendHubInbox` keeps the entry.
2. `noteNarratorDelivery` records `DeliveryHubOnly` sidecar.
3. Sidecar file becomes unreadable or corrupt (`readJSON` returns `sidecarErr != nil`).
4. Narrator retries with the same `--op-id` after a personal agent is online: `Store.HubInbox` (`store/hubinbox.go:278`) downgrades the unreadable sidecar to `DeliveryPending`, `narratorRetry` (`hubinbox.go:256`) gets `sidecarErr != nil`, `findDeliveredByToken` finds no AMQ message and returns `uncertain = false`, and `hubinbox.go:301` checks `if uncertain || x.DeliveryState == store.DeliveryAttempted` without checking `sidecarErr != nil`.
5. `narratorRetry` returns ready-to-deliver; `managed.post` writes `DeliveryAttempted`.
6. `managed.post` spawns `AMQ.Post`, sending an already-settled `DeliveryHubOnly` entry to AMQ.

*Path 2 (`NoDuplicateAMQDelivery`, 8 steps):*
1. Narrator keeps entry, writes `DeliveryAttempted`, spawns `AMQ.Post`, and is SIGKILLed while the orphan AMQ child is still running (mailbox still empty).
2. Sidecar becomes unreadable or corrupt (`sidecarErr != nil`).
3. Narrator retries with the same `--op-id`: `Store.HubInbox` maps the unreadable sidecar to `DeliveryPending`, `findDeliveredByToken` returns `found = false, uncertain = false`, and `hubinbox.go:301` omits `sidecarErr != nil`.
4. `managed.post` writes a fresh `DeliveryAttempted` and spawns a second `AMQ.Post` while the orphan AMQ child is still in flight -> duplicate AMQ delivery.

**Harm:**
The code explicitly anticipates unreadable/corrupt sidecars (`store/hubinbox.go:273`, `hubinbox.go:266`), yet fails open instead of failing closed whenever `findDeliveredByToken` finds no message yet. An orphan AMQ child in flight causes duplicate delivery to the personal agent, and an already-settled `DeliveryHubOnly` entry can be unexpectedly sent over AMQ.

**Go reproduction (verified against `f7382c15`):**
Replayed in scratch `TestProbeS1_CorruptSidecarAllowsNarratorOpIDDuplicateResend`: persisted an entry with `DeliveryAttempted` sidecar, overwrote the sidecar with `{corrupt`, and retried `managedSend` with the same `--op-id`. Result: `managedSend` returned `err = nil` and invoked `AMQ.Post` (`amq_calls = 1`).

**Suggested fix direction (reserved for est9):**
In `narratorRetry` (`internal/app/hubinbox.go:301`), fail closed when `sidecarErr != nil` (`if uncertain || sidecarErr != nil || x.DeliveryState == store.DeliveryAttempted`), and also treat structurally invalid sidecars (`store/hubinbox.go:272-276`) as uncertain rather than clean `DeliveryPending`.

---

## F2b: Discarded sidecar read error bypasses fail-closed guard on Operator `SendToNarrator --op-id` retry

**Property violated:** `NoDuplicateAMQDelivery` (8 steps) in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelayOperatorSidecarFault.cfg`).

**Code locations:**
- `internal/app/hubsend.go:156-179` (`SendToNarrator`)

**Counterexample (8 steps from TLC / `/statechart`):**
1. Operator runs `SendToNarrator --op-id`, keeps entry in Hub inbox, writes `DeliveryAttempted{AttemptedTo: [narr1]}`, spawns `AMQ.Post`, and is SIGKILLed while the orphan AMQ child is still running (or after `narr1` received the relay and the Epic was later revived with narrator `narr2`).
2. Sidecar file becomes unreadable or corrupt (`readJSON` returns `sidecarErr != nil`).
3. Operator retries `SendToNarrator` with the same `--op-id`: `hubsend.go:156` executes `d, hasSidecar, _ := e.Store.HubInboxDelivery(...)`, discarding `sidecarErr`.
4. Because `hasSidecar` is `false` and `d.AttemptedTo` is empty, `relayedAlready` scans only the current narrator (missing `narr1` if the narrator rotated) and returns `ok = false, uncertain = false`; `hubsend.go:176` (`uncertain || (hasSidecar && d.State == store.DeliveryAttempted)`) evaluates to `false`.
5. `SendToNarrator` writes a new `DeliveryAttempted` and spawns a second `AMQ.Post` relay -> duplicate operator control relay to the Epic's narrator.

**Harm:**
Duplicate `OpOperatorRelay` messages can be delivered to an Epic's narrator after an orphan crash or narrator rotation when the sidecar fails to read.

**Go reproduction (verified against `f7382c15`):**
Replayed in scratch `TestProbeS1_CorruptSidecarAllowsOperatorRelayDuplicateResend`: persisted an operator entry with `DeliveryAttempted` sidecar, overwrote the sidecar with `{corrupt`, and retried `SendToNarrator` with the same `--op-id`. Result: `SendToNarrator` returned `err = nil` and invoked `AMQ.Post` (`amq_calls = 1`).

**Suggested fix direction (reserved for est9):**
In `SendToNarrator` (`internal/app/hubsend.go:156, 176`), capture `sidecarErr` and return `FailedPrecondition` (`relay_delivery_pending`) whenever `sidecarErr != nil` and `relayedAlready` does not confirm delivery.
