---
name: verify-doorbell-confirm
description: >
  Formally verify rex-amq-adapter's Doorbell Inject, Hook Turn Ledger, and Watchdog Confirmation
  protocol (TLA+ safety and liveness under fairness) plus internal/screen parser fuzz invariants.
  Use before or after changing doorbell injection, confirmation polling, pending-doorbell cleanup,
  turn-ledger updates/CAS healing, activity assessment, watchdog stuck detection, or VT screen
  prompt-box/countdown/trust parsing.
---

# Verify Doorbell Inject, Turn Ledger, Watchdog Confirmation, and Screen Parsing

This project-local verification skill pairs two complementary checks:

1. **TLA+ model checking (`formal/doorbell-confirm/`)** checks every reachable interleaving of the
   Doorbell Inject, Hook Turn Ledger, `PaneTitle` CAS heal, concurrent mailbox drain, and Watchdog
   confirmation protocol at Go's real RPC and role boundaries, verifying both safety invariants and
   temporal liveness under fairness.
2. **Go native fuzzing (`internal/screen/fuzz_test.go`)** runs directly against the real Go VT
   screen parser to catch panics, cross-parser contradictions, user-draft misclassifications, and
   active permission-countdown misclassifications.

## Coverage & Sync Metadata

- **Sync commit**: `f7382c1505acc9a7f3ee5de73959371fe91d3a10`
- **Model files**:
  - `formal/doorbell-confirm/DoorbellConfirm.tla`
  - `formal/doorbell-confirm/DoorbellConfirm.cfg` (unconstrained faithful baseline: `Roles = {"worker", "stealth"}`, `AllowUserEditDuringErase = TRUE`; exposes baseline Findings 2 and 3 at `f7382c15`)
  - `formal/doorbell-confirm/DoorbellConfirmStealth.cfg` (isolated stealth-role frozen-OSC baseline; exposes baseline Finding 3 at `f7382c15`)
  - `formal/doorbell-confirm/DoorbellConfirmScoped.cfg` (full multi-profile, multi-OSC passing verification under explicit supervised non-stealth + quiescent-erase assumptions)
  - `formal/doorbell-confirm/DoorbellConfirmChart.cfg` (compact frozen-OSC `agy` slice under the 500-state chart budget)
  - `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (plain-English view labels for statechart rendering)
  - `formal/doorbell-confirm/check.sh` (reproducible TLC runner)
  - `formal/doorbell-confirm/FINDINGS.md` (open baseline defects verified against real code)
- **Code-level fuzz suite**:
  - `internal/screen/fuzz_test.go`
- **Covered production files and functions**:
  - `internal/core/inject.go`: `DecideWrite`, `decideWriteBox`, `Confirmation.Confirmed`, `DecideConfirm`
  - `internal/app/inject.go`: `Inject`, `injectLeased`, `inject`, `clearLeftover`, `erase`, `confirm`
  - `internal/store/turn.go`: `TurnRecord`, `UpdateTurn`, `Turn`, `PutTurn`, `ClearTurn`
  - `internal/core/watchdog.go`: `Stuck`, `MayMove`, `Delivered`, `Episode`
  - `internal/app/watchdog.go`: `watchdog`, `watchPeer`, `stepPeer`, `observe`, `report`
  - `internal/core/gateway.go`: `Stealth`
  - `internal/core/activity.go`: `HarnessProfile`, `AssessActivity`
  - `internal/app/activity.go`: `assessActivity`, `readTurn`, `inspectSurface`
  - `internal/app/hook.go`: `Hook`, `announce`, `recordTurn`, `recordTurnIdleAt`
  - `internal/app/title.go`: `PaneTitle`, `healTurnIdle`, `healTurnIdleCAS`
  - `internal/screen/promptbox.go`, `internal/screen/inspect.go`, `internal/screen/countdown.go`, `internal/screen/trust.go`, `internal/screen/shellprompt.go`: `Inspect`, `Check`, `BoxHolds`, `TrustScreen`, `PlainText`, `SelfDenyingCountdown`, `ShellPromptEmpty`

Check whether your change touches any covered file since the sync commit:

```bash
git diff --name-only f7382c1505acc9a7f3ee5de73959371fe91d3a10..HEAD -- \
  internal/core/inject.go \
  internal/app/inject.go \
  internal/store/turn.go \
  internal/core/watchdog.go \
  internal/app/watchdog.go \
  internal/core/gateway.go \
  internal/core/activity.go \
  internal/app/activity.go \
  internal/app/hook.go \
  internal/app/title.go \
  internal/screen/
```

Only advance the **Sync commit** line in this skill and in `formal/doorbell-confirm/DoorbellConfirm.tla`
after confirming that every TLA+ action, invariant, and fuzz assertion still accurately describes the
code at the new commit (or after updating them with `/maintain-formal-verification-skill`).

## Properties and Harms (Plain English)

### TLA+ Safety Invariants

1. **Never erase a user draft (`NeverEraseUserDraft`)**
   - *Property*: `SendKeys("ctrl+u")` (`erase`) never arrives while the terminal input box holds text typed by the user, across both crash-leftover cleanup (`clearLeftover`) and unconfirmed-write cleanup (`DecideConfirm`).
   - *Harm if broken*: Unsent human work in the agent's prompt box is silently wiped out.
   - *Baseline status at `f7382c15`*: Fails in unconstrained `DoorbellConfirm.cfg` (Finding 2: `CaptureVT` and `SendKeys("ctrl+u")` are separate RPCs with no atomic guard if the user types in between). Holds in `DoorbellConfirmScoped.cfg` under `AllowUserEditDuringErase = FALSE`.

2. **No false Accepted while our doorbell remains in the box (`NoFalseAcceptedWhileOursInBox`)**
   - *Property*: `Inject` never reports `Accepted` while our doorbell text is still sitting unsubmitted in the input box, even under frozen OSC `working`, a competing turn advancing `TurnRecord.Seq`, a same-sequence working heartbeat (`EventPostTool`), a competing OSC `idle -> working` rise, concurrent mailbox drain (`Accepted/nothing_unread`), or a `CaptureVT` error.
   - *Harm if broken*: `amq wake` stops retrying an undelivered cohort, silently stranding unread mail while the doorbell sits unsent in the prompt box.

3. **Pending marker survives crashes and I/O failures while our doorbell is in the box (`PendingPreservedWhileOursInBox`)**
   - *Property*: Whenever our doorbell sits unsubmitted in the input box, `Store.Pending` remains recorded until submission is confirmed or `ctrl+u` erasure is verified by a follow-up `CaptureVT`.
   - *Harm if broken*: After an injector crash or capture/erase error, the next attempt forgets which text is ours and permanently defers on its own stale doorbell as if it were a user draft.

4. **Turn ledger sequence never regresses (`TurnSeqMonotonic`)**
   - *Property*: Within a live incarnation, `TurnRecord.Seq` never decreases across explicit turn opens (`recordTurn`), same-sequence working heartbeats (`EventPostTool`), and delayed `PaneTitle` idle-heal callbacks (`healTurnIdleCAS`).
   - *Harm if broken*: A stale callback overwrites a newer turn's state or breaks causal `PostTurnSeq > PreTurnSeq` confirmation.

5. **Watchdog never alarms on fresh backed work (`WatchdogRespectsBackedWorking`)**
   - *Property*: `core.Stuck` never reports a peer stuck on a streak of backed `CodeAgentWorking` deferrals while `TurnWorking` is within `Profile.MaxQuiet`.
   - *Harm if broken*: The orchestrator is spammed with false stuck alerts during ordinary long-running tool calls.

### TLA+ Temporal Liveness Properties (Under Fairness)

6. **No permanent silent starvation under frozen OSC working (`NoSilentStarvationUnderFrozenOSC` / `NoPermanentSilentStarvation`)**
   - *Property*: Whenever unread mail waits and OSC 7501 stays frozen at `working` (whether the turn ledger is absent, from a dead incarnation, stuck quiet in `TurnWorking` past `MaxQuiet`, or settled in `TurnIdle` on `agy` or `codex`), the mail eventually resolves: drained concurrently, legitimately `Accepted` (including `Accepted/nothing_unread` on empty admission), or surfaced to the orchestrator by Watchdog.
   - *Harm if broken*: Mail stalls forever in silence (`antigravity-cli#1915` / frozen external status), leaving the peer idle and the orchestrator blind.
   - *Baseline status at `f7382c15`*: Fails for `Stealth` (`narrator` / `personal`) and unsupervised handles in `DoorbellConfirmStealth.cfg` / `DoorbellConfirm.cfg` (Finding 3: `internal/app/watchdog.go:51` skips `core.Stealth(r.Role)`). Holds in `DoorbellConfirmScoped.cfg` for supervised non-stealth Epic members (`Roles = {"worker"}`) when watchdog notification delivery eventually succeeds.

### Go Native Fuzz Invariants (`internal/screen/fuzz_test.go`)

7. **Parser panic-freedom and cross-API agreement (`FuzzInspectAndParsersNoPanic`)**
   - *Property*: Arbitrary raw VT/ANSI/UTF-8 bytes never panic any exported `internal/screen` function, and `Inspect`, `Check`, `BoxHolds`, `TrustScreen`, and `SelfDenyingCountdown` always agree.
   - *Harm if broken*: Malformed terminal output crashes the injector or causes conflicting safety verdicts.

8. **User drafts are never misclassified as `BoxEmpty` (`FuzzDraftNeverBoxEmpty`, `FuzzShellPromptEmptyRejectsDrafts`)**
   - *Property*: Non-blank user drafts in any supported harness box (with non-dim, non-hint styling) or after a recognized shell prompt are never classified as empty and never match a distinct doorbell as `OursInBox`.
   - *Harm if broken*: The injector types a doorbell + Enter over the user's half-written prompt or shell command.

9. **Active Claude permission countdown dialogs are never misclassified as `BoxEmpty` (`FuzzCountdownNeverBoxEmpty`)**
   - *Property*: A screen with an active bottom-anchored Claude Code self-denying permission countdown (`SelfDenyingCountdown == true`) is never classified as `BoxEmpty`.
   - *Harm if broken*: If OSC `blocked` is absent or delayed, the injector treats the dialog as an empty prompt and sends Enter into the highlighted `1. Yes` option, auto-approving an unattended dangerous action.
   - *Baseline status at `f7382c15`*: Fails on `FuzzInspectAndParsersNoPanic/seed#5` and `FuzzCountdownNeverBoxEmpty/seed#2,#3` (Finding 1 in `formal/doorbell-confirm/FINDINGS.md`).

## How to Run

### 1. Run the TLA+ safety and liveness model checks

Run the full runner (scoped passing configs + unconstrained baseline configs that fail loudly on open baseline Findings 2 and 3):

```bash
./formal/doorbell-confirm/check.sh
```

Run only the explicitly scoped passing configs (`DoorbellConfirmScoped.cfg` + `DoorbellConfirmChart.cfg`, assuming supervised non-stealth workers and no user typing across the `CaptureVT -> ctrl+u` RPC gap):

```bash
./formal/doorbell-confirm/check.sh --scoped
```

Run a single specific config (for example, to isolate Finding 2 or Finding 3):

```bash
./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirm.cfg
./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmStealth.cfg
```

Every invocation uses a temporary `-metadir` that is removed on exit, leaving the working tree clean.

### 2. Inspect TLC results and draw statecharts with `/statechart`

Use the `/statechart` skill whenever TLC reports an invariant or temporal violation, or when you want
to render the passing statechart diagram:

- **On a failure**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with the
  failing config (`DoorbellConfirm.cfg` or `DoorbellConfirmStealth.cfg`) and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to get the shortest counterexample path in plain English.
- **On a pass**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with
  `formal/doorbell-confirm/DoorbellConfirmChart.cfg` and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to render the complete passing Mermaid statechart.

### 3. Run the `internal/screen` Go native fuzz suite

Run the seed corpus with the race detector:

```bash
go test -race -v ./internal/screen -run '^Fuzz'
```

Run bounded fuzzing across every `Fuzz*` target:

```bash
for fn in $(go test -list '^Fuzz' ./internal/screen | grep '^Fuzz'); do
  go test ./internal/screen -run='^$' -fuzz="^${fn}\$" -fuzztime=3s || exit 1
done
```

Check `formal/doorbell-confirm/FINDINGS.md` for open product defects uncovered by these checks that
await a separate product-fix decision.

## Interpreting Failures: Real Bug vs. Modeling Error

When a check fails, do **not** weaken the property to make it pass:

1. **Read the trace in code terms**: use `/statechart` to get the shortest numbered step sequence for
   TLA+ failures, or inspect the failing input reported by `go test -fuzz`.
2. **Replay against the real Go code**: map each step in the trace to the exact `file:line` in
   `internal/core/`, `internal/app/`, `internal/store/`, or `internal/screen/`, and run a
   race-enabled Go reproducer against the real functions.
   - If the real Go code reproduces the bad outcome, you found a **real product bug**. Keep the
     property intact, record the counterexample, `file:line`, and harm in
     `formal/doorbell-confirm/FINDINGS.md`, and escalate or fix the product code under authorization.
   - If a step in the TLA+ trace is impossible in the real Go code (for example, a guard in Go was
     omitted in TLA+), it is a **modeling error**. Tighten the TLA+ action to match the real Go
     guard, cite the `file:line` comment, and rerun `./formal/doorbell-confirm/check.sh`.
   - If an intended code change altered the protocol (for example, a new confirmation edge, a
     compare-and-clear erase primitive, or stealth-role escalation), update `DoorbellConfirm.tla`,
     its configs, `DoorbellConfirm.view.mjs`, and this skill using `/maintain-formal-verification-skill`,
     prove the updated check still catches a scratch break, and then advance the sync commit.

## Bounds, Assumptions, and Out of Scope

- **Model bounds**:
  - Single handle / single block (cross-block lease migration and `LockInject` mutual exclusion are
    covered by Slice 2's adopt/lease verification and `internal/app/inject_lease_test.go`).
  - `Profiles = {"agy", "codex"}` (`agy` exercises `OSCWorkingIsTurn = false` + `PaneTitle` CAS heal;
    `codex` exercises `OSCWorkingIsTurn = true`, which also represents `claude` and `pi`'s OSC rule).
  - `OSCModes = {"normal", "frozen_working", "absent"}`.
  - `Roles = {"worker", "stealth"}` in `DoorbellConfirm.cfg`; restricted to `Roles = {"worker"}`
    (supervised non-stealth Epic member in an orchestrator session) in `DoorbellConfirmScoped.cfg`
    and `DoorbellConfirmChart.cfg`.
  - `AllowUserEditDuringErase = TRUE` in `DoorbellConfirm.cfg` (models the real `CaptureVT` ->
    `SendKeys("ctrl+u")` RPC gap); `FALSE` in `DoorbellConfirmScoped.cfg` and
    `DoorbellConfirmChart.cfg` (assumes user quiescence during erase RPCs).
  - `MaxSeq = 2` (covers Turn 0 -> Turn 1 -> Turn 2, competing turns, same-sequence `EventPostTool`
    heartbeats at `MaxSeq`, and stale `PaneTitle` CAS); `MaxSeq = 1` in `DoorbellConfirmChart.cfg`
    to stay under the 500-state chart budget.
  - `MaxFaults = 2` (any combination of up to 2 crashes, capture/write/erase/inbox/state/report failures,
    same-sequence heartbeats, async user draft edits, or normal-OSC flips per trace).
- **Fairness assumptions for liveness (`DoorbellConfirmScoped.cfg`)**:
  - Weak fairness holds on progress-making protocol steps (`InjClearLeftoverCapture`,
    `InjEraseSendKeys`, `InjEraseVerify`, `InjAssessReady`, `InjAdmitEmpty`, `InjAdmitNonEmpty`,
    `InjSetPending`, `InjWriteBoundaryAbort`, `InjWriteDoorbell`, `InjConfirmPoll*`,
    `InjConfirmTimeoutCapture`, `QuietTimeoutMaxQuiet`, `ClockAdvanceStuckFor`, `WatchdogReport`).
  - Liveness holds for **supervised non-stealth participants** (`role = "worker"`) assuming
    watchdog notification delivery eventually succeeds (`WatchdogReportFail` is bounded by
    `MaxFaults`). `MailboxDrain` is not fair (liveness holds even when mail is never drained
    independently).
  - Environmental disturbances (crashes, transient Rex/inbox/state/notification errors, spontaneous user
    typing, normal-OSC flapping, same-sequence heartbeats) are finite per trace (`MaxFaults`).
- **Explicitly out of scope**:
  - Pre-write user typing during the `assessActivity(FullScreen)` -> `admit()` -> `assessActivity(NoScreen)` -> `Rex.Write` window (separate from the `ctrl+u` erase race captured by Finding 2).
  - Multi-block layout recovery (`DetachBlock` -> `ResizeBlock` -> `MoveBlock` overflow placement
    episodes in `internal/app/watchdog.go`); `WatchdogReport` here models the `core.Stuck` gate,
    role eligibility (`Stealth`), and orchestrator notification delivery.
  - Claude Code background-job supervisor (`SignalSupervisor`) and `internal/app/blocked.go`'s
    separate `AwaitingUser` reporting loop.
  - `amq wake` backoff scheduling and disk/filesystem corruption outside `WriteAtomic`.
