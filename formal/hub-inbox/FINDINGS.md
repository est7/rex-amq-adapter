# Formal Verification Findings: Hub Inbox, Relay & Personal Failover

## Current status

The narrator was retired: the Epic's lead runs it, the Operator's `hub send` /
`hub reply` relay goes straight to the lead (`SendToLead`), and the Hub inbox
keeps hand-backs and attention rows without an op id or a delivery sidecar.
With it went narrator-to-personal mail, its Hub-only settlement, and personal
failover redelivery, so `PersonalFailover.tla` and the narrator configurations
of `HubInboxRelay.tla` were removed. `HubInboxRelay.tla` now models the
Operator relay alone, in two configurations (`HubInboxRelay.cfg`, intact
sidecars; `HubInboxRelaySidecarFault.cfg`, unreadable sidecars), and both pass.
F2b below still holds for that relay; F1 and F2a describe retired code and
stay as history.


Last verified against product commit `7f1a99d94224f9fbe102ed1ece5491334226d271` (originally discovered on `f7382c1505acc9a7f3ee5de73959371fe91d3a10`).

All three findings discovered on `f7382c15` (F1, F2a, F2b) have been fixed in Go with `-race` regression tests, and both TLA+ models (`HubInboxRelay.tla` and `PersonalFailover.tla`) have been synced 1-to-1 to the fixed code without weakening any safety or liveness property. All five TLC configurations in `./formal/hub-inbox/check.sh` now pass cleanly.

## Summary

| ID | Property Previously Violated | Model / Config | Status on `f7382c15` | Status on `7f1a99d9` |
| --- | --- | --- | --- | --- |
| **F1** | `EventualPersonalFailover` (liveness) | `PersonalFailover.tla` / `PersonalFailover.cfg` | FAIL (mid-delivery departure race) | **RESOLVED** (`7f1a99d9`; 15,057 distinct states, PASS) |
| **F2a** | `NoAutoResendWhenAttemptedOrUncertain`, `SettledHubOnlyNeverSendsAMQ`, & `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelaySidecarFault.cfg` | FAIL (sidecar error ignored on narrator retry) | **RESOLVED** (`99d9cf98` / `7f1a99d9`; 616 distinct states, PASS) |
| **F2b** | `NoAutoResendWhenAttemptedOrUncertain` & `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` / `HubInboxRelayOperatorSidecarFault.cfg` | FAIL (sidecar error discarded on operator retry) | **RESOLVED** (`99d9cf98` / `7f1a99d9`; 276 distinct states, PASS) |

All five TLC configurations **PASS** on `7f1a99d94224f9fbe102ed1ece5491334226d271`:
- `HubInboxRelay.cfg` (narrator `--op-id`, intact sidecars): 1,116 states generated, 334 distinct states — **PASS**.
- `HubInboxRelayOperator.cfg` (operator `--op-id`, intact sidecars): 612 states generated, 164 distinct states — **PASS**.
- `HubInboxRelaySidecarFault.cfg` (narrator `--op-id`, unreadable/corrupt sidecar fault): 2,237 states generated, 616 distinct states — **PASS**.
- `HubInboxRelayOperatorSidecarFault.cfg` (operator `--op-id`, unreadable/corrupt sidecar fault): 1,150 states generated, 276 distinct states — **PASS**.
- `PersonalFailover.cfg` (narrator routing, pre/post gateway checks, mid-delivery failover, chained redelivery, adoption sweep): 48,033 states generated, 15,057 distinct states — **PASS** (without assuming `Collect` fairness).

---

## F1 (Resolved at `7f1a99d9`): Mid-delivery personal departure stranded AMQ mail with no failover to an already-live Hub peer

**Property:** `EventualPersonalFailover` in `formal/hub-inbox/PersonalFailover.tla` (`PersonalFailover.cfg`).

**Original root cause on `f7382c15`:**
- When a routed personal agent (`p1` or `p2`) departed and ran `finishDeparture` (scanning an empty inbox and clearing `Unfinished = false`) after `Env.post` passed `checkedRecipients` and before `AMQ.Post` wrote its inbox, `managed.post` ran `repairWakers`, skipped `!rec.Live()`, recorded `DeliveryDelivered`, and exited 0.
- The same race existed inside `redeliverOne` when a failover recipient itself departed mid-`Env.post` while another Hub peer was live.
- `Collect` (`collectOne`) also skipped departed personal agents once `Unfinished` was `false`, leaving the message stranded unread indefinitely while a live Hub peer sat idle.

**Fix (`7f1a99d94224f9fbe102ed1ece5491334226d271`):**
- `internal/app/managed.go:356-358, 487-520` (`managed.post`, `failoverDepartedPersonal`): after narrator delivery (`sent.ID != ""`) and `noteNarratorDelivery`, inspect each personal recipient via `agentOf`; if `!rec.Live()`, run `redeliverFromTargets(ctx, rec)` immediately and repair wakers for any live failover targets.
- `internal/app/route.go:352-491` (`redeliverFrom`, `redeliverFromTargets`, `redeliverOne`, `redeliverOneStep`): release `LockRedelivery(curID)` at the end of `redeliverOneStep`, then check `agentOf(targetHandle)` outside the lock; if the failover target itself departed mid-`Env.post`, chain a follow-up hop (bounded by `maxRedeliverHops`) without nesting `LockRedelivery` or `LockHandle`.
- `internal/app/lifecycle.go:407-411` (`collectOne`): for finished departed personal agents (`!rec.Live()`, `!Unfinished`, `placed(rec)`, `!quietDeparture`), run `redeliverFrom(ctx, rec)` as an additional crash-recovery safety net.

**Go `-race` regression tests (`internal/app/hub_route_test.go`):**
- `TestMidDeliveryPersonalDepartureFailsOverToLivePeer`
- `TestRedeliverOneTargetDepartsMidPostFailsOverToNextLivePeer`
- `TestCollectFailsOverUnreadMailInFinishedDepartedPersonal`

---

## F2a (Resolved at `99d9cf98` / `7f1a99d9`): Unreadable or invalid delivery sidecar bypassed fail-closed guard on narrator `--op-id` retry

**Properties:** `NoAutoResendWhenAttemptedOrUncertain`, `SettledHubOnlyNeverSendsAMQ`, and `NoDuplicateAMQDelivery` in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelaySidecarFault.cfg`).

**Original root cause on `f7382c15`:**
- `Store.HubInbox` (`internal/store/hubinbox.go:272-279`) downgraded unreadable or structurally inconsistent delivery sidecars to `DeliveryPending`, and `narratorRetry` (`internal/app/hubinbox.go:301`) checked `if uncertain || x.DeliveryState == store.DeliveryAttempted` without checking `sidecarErr != nil`.
- On a clean-negative mailbox scan (for example, an already-settled `DeliveryHubOnly` entry after a personal agent joined, or an in-flight orphan AMQ child before it wrote the recipient inbox), retry proceeded to auto-resend.

**Fix (`99d9cf987e558019d0c448205fc0ae4c669c0588`):**
- `internal/store/hubinbox.go:59, 242-270, 293-342` (`DeliveryUncertain`, `normalizeHubInboxDelivery`, `Store.HubInboxDelivery`, `Store.HubInbox`): validate decoded sidecars in one place, return `err != nil` for unreadable, corrupt, or structurally inconsistent sidecars, map `err != nil` to `DeliveryUncertain` in `Store.HubInbox` (never `DeliveryPending`), and refuse removal in `ClearHubInboxAttempt` on invalid sidecars.
- `internal/app/hubinbox.go:256-318, 607` (`narratorRetry`, `hubInbox`): reconcile `DeliveryUncertain` entries from mailboxes so actual deliveries still recover and repair the sidecar, and fail closed (`uncertain: true`) whenever `uncertain || sidecarErr != nil || x.DeliveryState == store.DeliveryAttempted || x.DeliveryState == store.DeliveryUncertain || (hasSidecar && d.State == store.DeliveryAttempted)`.

**Go `-race` regression tests:**
- `internal/store/hubinbox_test.go`: `TestHubInboxUnreadableAndInvalidSidecarsDoNotDowngradeToPending`
- `internal/app/hubinbox_test.go`: `TestNarratorOpIDCorruptAttemptedSidecarWithOrphanChildFailsClosed`, `TestNarratorOpIDCorruptHubOnlySidecarNeverSendsToAMQ`

---

## F2b (Resolved at `99d9cf98` / `7f1a99d9`): Discarded sidecar read error bypassed fail-closed guard on Operator `SendToNarrator --op-id` retry

**Properties:** `NoAutoResendWhenAttemptedOrUncertain` and `NoDuplicateAMQDelivery` in `formal/hub-inbox/HubInboxRelay.tla` (`HubInboxRelayOperatorSidecarFault.cfg`).

**Original root cause on `f7382c15`:**
- `SendToNarrator` (`internal/app/hubsend.go:156`) discarded `sidecarErr` via `_`, so on an unreadable or corrupt sidecar with an in-flight orphan relay child or rotated narrator, `relayedAlready` saw no match in the current narrator's inbox and `SendToNarrator` auto-resent a duplicate `OpOperatorRelay`.

**Fix (`99d9cf987e558019d0c448205fc0ae4c669c0588`):**
- `internal/app/hubsend.go:156-185` (`SendToNarrator`): capture `sidecarErr` from `Store.HubInboxDelivery` (which also rejects structurally invalid sidecars via `normalizeHubInboxDelivery`); still allow mailbox recovery via `relayedAlready`, and otherwise fail closed with `fault.FailedPrecondition` (`reason: "relay_delivery_pending"`) whenever `uncertain || sidecarErr != nil || hasSidecar`.

**Go `-race` regression tests (`internal/app/hubsend_test.go`):**
- `TestOperatorSendOpIDCorruptSidecarWithOrphanChildFailsClosed`
- `TestOperatorSendOpIDCorruptSidecarAfterNarratorRotationFailsClosed`
