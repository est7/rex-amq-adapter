---
name: verify-hub-inbox
description: >
  Model-check rex-amq-adapter Hub inbox durability, narrator/operator --op-id
  crash recovery, and personal failover with TLA+ whenever editing
  internal/store/hubinbox.go, internal/app/hubinbox.go,
  internal/app/hubsend.go, internal/app/route.go, or Hub-linked mail/departure
  orchestration in internal/app/managed.go, internal/app/lifecycle.go,
  internal/app/gateway.go, or internal/app/adopt.go.
---

# Verify Hub Inbox, Relay & Personal Failover

Run the TLA+ model checker (`./formal/hub-inbox/check.sh`) whenever a change touches Hub inbox persistence, narrator or operator `--op-id` deduplication and reconciliation, or personal-agent routing and departure failover.

## Sync Record

- **Sync commit:** `f7382c1505acc9a7f3ee5de73959371fe91d3a10`
- **Covered files and functions:**
  - `internal/store/hubinbox.go`: `AppendHubInbox`, `LockHubInboxOp`, `HubInbox`, `HubInboxDelivery`, `PutHubInboxDelivery`, `ClearHubInboxAttempt`
  - `internal/app/hubinbox.go`: `narratorOpKey`, `keepNarratorMail`, `narratorRetry`, `noteNarratorAttempt`, `clearNarratorAttempt`, `noteNarratorDelivery`, `findDeliveredByToken`
  - `internal/app/hubsend.go`: `SendToNarrator`, `relayedAlready`
  - `internal/app/route.go`: `routeNarratorMail`, `livePersonal`, `mostRecentPersonal`, `redeliverFrom`, `redeliverOne`, `redeliverPending`
  - Orchestrating callers modeled at their Go concurrency boundaries: `internal/app/managed.go` (`managed.post` pre-append `admits`, `keepNarratorMail`, `Env.post`, `repairWakers`, `noteNarratorDelivery`), `internal/app/gateway.go` (`gatewayEndpoint`, `admits`, `Env.post`, `checkedRecipients`), `internal/core/hub.go` (`LinkMatchesPersonal`), `internal/app/lifecycle.go` (`park`, `finishDeparture`, `collectOne`), `internal/app/adopt.go` (`Adopt` -> `redeliverPending`)

Before relying on a pass, check whether covered files changed after the sync commit:

```sh
git diff --stat f7382c1505acc9a7f3ee5de73959371fe91d3a10..HEAD -- \
  internal/store/hubinbox.go internal/app/hubinbox.go internal/app/hubsend.go \
  internal/app/route.go internal/app/managed.go internal/app/gateway.go \
  internal/app/lifecycle.go internal/app/adopt.go internal/core/hub.go
```

If any covered file changed, update `formal/hub-inbox/*.tla` to match the new indivisible Go steps first, then advance the sync commit above only after confirming the models faithfully describe the code at the new commit.

## Properties and Harms

| Property | Spec | Plain-English Promise | Harm if Broken |
| --- | --- | --- | --- |
| `NoSilentDropOnAcceptedWrite` | `HubInboxRelay.tla` | Once `AppendHubInbox` syncs a line and returns accepted, the entry stays readable in `inbox.jsonl` across torn-line crashes, repairs, and AMQ failures. | An accepted hand-back, narrator update, or operator directive vanishes from the Hub inbox. |
| `UniqueRequestHashPerOpScope` | `HubInboxRelay.tla` | One `(Hub, Epic, opID)` (narrator) or `(Hub, "operator", opID)` (operator) binds to at most one immutable normalized request; conflicting reuse is refused. | Reusing an `--op-id` silently overwrites an earlier message or delivers a different payload under the old key. |
| `NoAutoResendWhenAttemptedOrUncertain` | `HubInboxRelay.tla` | An `--op-id` retry enters the AMQ send path only after a clean-negative reconciliation of a genuinely absent, readable sidecar — never after an uncertain mailbox scan, an unresolved `DeliveryAttempted` sidecar, or an unreadable sidecar error. | A retry auto-resends into uncertainty even when no copy is visible yet, racing an orphan AMQ child or violating settled state. |
| `NoDuplicateAMQDelivery` | `HubInboxRelay.tla` | Under `--op-id`, at most one AMQ delivery can be in flight or delivered; legitimate retry after a clean AMQ exit and `ClearHubInboxAttempt` is allowed, but never concurrently with an orphan child or after delivery. | Crash recovery sends duplicate notifications or duplicate operator control directives. |
| `SettledHubOnlyNeverSendsAMQ` | `HubInboxRelay.tla` | Once a narrator `--op-id` entry settles as `DeliveryHubOnly` (no live personal agent), retries replay `routed_to: hub` and never later send it to AMQ. | A historical Hub-only entry unexpectedly fires an AMQ message when a personal agent later joins. |
| `AttemptMarkerPrecedesAMQ` | `HubInboxRelay.tla` | Every `AMQ.Post` spawn (including retries after a clean failure) is guarded by a freshly persisted, readable `DeliveryAttempted` sidecar whose `AttemptedTo` matches the caller's target. | A retry after a clean failure spawns AMQ without a fresh target-matched attempt marker, breaking subsequent orphan reconciliation. |
| `HubInboxAlwaysVisible` | `PersonalFailover.tla` | Every completed Hub-linked narrator send is durably present in `inbox.jsonl` even if all personal agents depart. | Operator loses visibility of narrator reports when personal tabs close. |
| `RefusedNeverKeepsOrDelivers` | `PersonalFailover.tla` | When pre-append `admits(o)` refuses a send (for example, a non-preferred Hub peer departed before `admits`), nothing is appended to the Hub inbox or sent to AMQ. | A refused send leaks a phantom Hub inbox entry or partial AMQ delivery. |
| `AdoptSweepRespectsHandleLock` | `PersonalFailover.tla` | After `Adopt` publishes a new lease under `LockLifecycle`, `provisionHeld` / `finishAdoption` waits for `LockHandle(p)` before `redeliverPending` runs when a superseded `finishDeparture` holds that handle lock. | Post-adoption sweep races a superseded departure finisher on the same handle. |
| `EventualPersonalFailover` | `PersonalFailover.tla` | Whenever an AMQ-delivered narrator message lands on a personal agent that departs unread while another Hub personal agent is live, a live personal agent eventually receives or has read it. | Narrator mail is stranded unread in a departed personal agent's mailbox while a live personal peer sits idle. |

## Run the Verification

```sh
./formal/hub-inbox/check.sh
```

The runner checks five configurations (all finishing in a few seconds with no untracked artifacts left in the worktree):
1. `HubInboxRelay.cfg` — narrator `--op-id` under intact atomic sidecars.
2. `HubInboxRelayOperator.cfg` — operator `SendToNarrator --op-id` under intact atomic sidecars.
3. `HubInboxRelaySidecarFault.cfg` — narrator `--op-id` with unreadable/corrupt sidecar reads (`AllowSidecarError = TRUE`).
4. `HubInboxRelayOperatorSidecarFault.cfg` — operator relay `--op-id` with unreadable/corrupt sidecar reads (`AllowSidecarError = TRUE`).
5. `PersonalFailover.cfg` — narrator routing, pre-append `admits` vs post `checkedRecipients`, mid-delivery personal departure, split-step `finishDeparture`/`redeliverOne`, and post-adoption `redeliverPending`.

## Read Results with `/statechart`

Use the `/statechart` skill to read every TLC result and render plain-English diagrams:
- On a failure, load `/statechart` on the failing spec with its `.cfg` and `.view.mjs` (`formal/hub-inbox/HubInboxRelay.view.mjs` or `formal/hub-inbox/PersonalFailover.view.mjs`) into a scratch directory outside the repo to get the shortest counterexample path in plain words.
- On a pass, load `/statechart` on `HubInboxRelay.tla` (`HubInboxRelay.cfg` or `HubInboxRelayOperator.cfg`) with `HubInboxRelay.view.mjs` to inspect the full statechart.

## Known Findings at Sync Commit `f7382c15`

At `f7382c1505acc9a7f3ee5de73959371fe91d3a10`, configurations 1 and 2 pass, while configurations 3, 4, and 5 fail on genuine bugs reproduced in Go (documented with exact counterexamples, `file:line`, and `-race` repros in `formal/hub-inbox/FINDINGS.md`):
- **F1 (`PersonalFailover.cfg`):** mid-delivery personal departure strands AMQ mail because `repairWakers` skips departed recipients and `Collect` skips finished departures.
- **F2a (`HubInboxRelaySidecarFault.cfg`):** `narratorRetry` omits `sidecarErr != nil` from its fail-closed guard.
- **F2b (`HubInboxRelayOperatorSidecarFault.cfg`):** `SendToNarrator` discards `sidecarErr` via `_`.

Do not weaken any property or model to make `./formal/hub-inbox/check.sh` pass. Fix the underlying Go code when authorized, update the matching model action to reflect the fixed Go step, confirm `./formal/hub-inbox/check.sh` passes, and advance the sync commit.

## Telling a Real Bug from a Modeling Error

When `./formal/hub-inbox/check.sh` reports a new violation:
1. Read the shortest counterexample using `/statechart`.
2. Replay each step of the counterexample against the real Go code (as a focused Go test or trace).
3. If the real Go code exhibits the failure, it is a real bug: fix the Go code (or document it in `formal/hub-inbox/FINDINGS.md` if fixes are out of scope) — never weaken the invariant.
4. If the real Go code forbids one of the steps (for example, a lock or guard the model omitted), tighten that single action in `.tla` with a `file:line` comment pointing to the Go guard, and re-run `./formal/hub-inbox/check.sh`.

## Bounds and Out of Scope

- **Bounds:** `HubInboxRelay.tla` models one `(Hub, Epic, opID)` or `(Hub, "operator", opID)` scope, two normalized requests (`"r1"`, `"r2"`), two delivery targets (`"t1"`, `"t2"`), and `amqSpawned <= 2`. `PersonalFailover.tla` models one Hub-linked narrator message, two Hub personal agents (`"p1"` as `PreferredPersonal`/`l.Personal`, `"p2"` as peer), separate steps for `admits`, `AppendHubInbox`, `checkedRecipients`, `amq.Unread` snapshot vs `LockRedelivery`+recheck+`mostRecentPersonal` selection, `redeliverOne` AMQ write and `PutRedelivery`, `sameDeparture`-guarded `FinishDeparture`, lease publication (`AdoptPersonal`) vs `LockHandle`-gated `AdoptProvision`, and post-adoption `redeliverPending`, with at most one `AdoptPersonal` transition (permitted from both departed and unfinished-departure states even while the peer is live).
- **Out of scope:** JSON marshaling and `HubInboxMaxLine` byte limits (covered by Go unit tests in `internal/store/hubinbox_test.go`), `narratorOpKey` length-prefixed string collision resistance across multiple Epics (covered by `TestNarratorOpIDScopedByHubAndEpic`), 7-day `ReserveFor` identity expiry (`forgetIfOver`), `routeNarratorReply` (narrator `mail reply`, which does not take `--op-id` and is not Hub-inbox-backed), and OS/filesystem violations of `flock` or atomic rename semantics.
