---
name: verify-doorbell-confirm
description: >
  Formally verify rex-amq-adapter's Doorbell Inject, Hook Turn Ledger, and Watchdog Confirmation
  protocol (TLA+ safety and liveness under fairness) plus internal/detect evaluator fuzz invariants.
  Use before or after changing doorbell injection, confirmation polling, pending-doorbell cleanup,
  turn-ledger updates/CAS healing, activity assessment, watchdog stuck detection, or VT screen
  prompt-box/countdown/trust parsing.
---

# Verify Doorbell Inject, Turn Ledger, Watchdog Confirmation, and Screen Parsing

This project-local verification skill pairs two complementary checks:

1. **TLA+ model checking (`formal/doorbell-confirm/`)** checks every reachable interleaving of the
   Doorbell Inject, Hook Turn Ledger, `PaneTitle` CAS heal, concurrent mailbox drain, `eraseIfOurs`
   pre-erase check, and Watchdog/Inject stuck-delivery escalation protocol at Go's real RPC and role
   boundaries, verifying both safety invariants and temporal liveness under fairness.
2. **Go native fuzzing (`internal/detect/fuzz_test.go`)** runs directly against the real Go VT
   decoder and evaluator to catch panics, cross-parser contradictions, user-draft misclassifications, and
   active permission-countdown misclassifications.

## Coverage & Sync Metadata

- **Sync commit**: `a2aa4ffdb19d6a206ff1d4ae72c29eb64f04d490`
- **Model files**:
  - `formal/doorbell-confirm/DoorbellConfirm.tla`
  - `formal/doorbell-confirm/DoorbellConfirm.cfg` (full in-adapter verification across `Roles = {"worker", "stealth"}`, `Profiles = {"agy", "codex"}`, `OSCModes = {"normal", "frozen_working", "absent"}`, `AllowPaneTitle = TRUE`, `AllowDrain = TRUE`, `AllowUserEditDuringErase = FALSE`)
  - `formal/doorbell-confirm/DoorbellConfirmStealth.cfg` (dedicated Stealth/unsupervised-role `personal`/`consultant` frozen-OSC verification)
  - `formal/doorbell-confirm/DoorbellConfirmChart.cfg` (compact frozen-OSC `agy` slice under the 500-state chart budget)
  - `formal/doorbell-confirm/DoorbellConfirmUnfencedErase.cfg` (explicit external Rex-server RPC gap config with `AllowUserEditDuringErase = TRUE`; intentionally exposes the residual `CaptureVT -> SendKeys("ctrl+u")` IPC boundary)
  - `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (plain-English view labels for statechart rendering)
  - `formal/doorbell-confirm/check.sh` (reproducible TLC runner)
  - `formal/doorbell-confirm/FINDINGS.md` (resolved defects and documented external Rex RPC boundary)
- **Code-level fuzz suite**:
  - `internal/detect/fuzz_test.go`
- **Covered production files and functions**:
  - `internal/core/inject.go`: `DecideWrite`, `decideWriteBox`, `Confirmation.Confirmed`, `DecideConfirm`
  - `internal/app/inject.go`: `Inject`, `injectLeased`, `inject`, `clearLeftover`, `eraseIfOurs`, `confirm`
  - `internal/store/turn.go`: `TurnRecord`, `UpdateTurn`, `Turn`, `PutTurn`, `ClearTurn`
  - `internal/core/watchdog.go`: `Stuck`, `MayMove`, `Delivered`, `Episode`
  - `internal/app/watchdog.go`: `watchdog`, `watchPeer`, `stepPeer`, `observe`, `report`, `checkUnsupervisedStuck`, `shouldEscalateFromInject`, `watchStuckDelivery`, `recordStuckDeliveryReport`, `clearStuckDeliveryEpisode`
  - `internal/core/role.go`: `RoleCaps`, `Stealth`
  - `internal/core/activity.go`: `AssessActivity` (fed `detect.Verdict` and `detect.Tuning`)
  - `internal/app/activity.go`: `assessActivity`, `readTurn`, `inspectBox`
  - `internal/app/hook.go`: `Hook`, `announce`, `recordTurn`, `recordTurnIdleAt`
  - `internal/app/title.go`: `PaneTitle`, `healTurnIdle`, `healTurnIdleCAS`
  - `internal/detect/evaluate.go`, `internal/detect/decode.go`, `internal/detect/profiles/*.toml`: `Evaluate`, `PlainText`, `inputBox`, `ruledBox`, `dialogBelow`, `textRows`, `softWrapped`, `shellPromptEmpty`, and the claude profile's `claude.permission_countdown` dialog

Check whether your change touches any covered file since the sync commit:

```bash
git diff --name-only a2aa4ffdb19d6a206ff1d4ae72c29eb64f04d490..HEAD -- \
  internal/core/inject.go \
  internal/app/inject.go \
  internal/store/turn.go \
  internal/core/watchdog.go \
  internal/app/watchdog.go \
  internal/core/role.go \
  internal/core/activity.go \
  internal/app/activity.go \
  internal/app/hook.go \
  internal/app/title.go \
  internal/detect/
```

Only advance the **Sync commit** line in this skill and in `formal/doorbell-confirm/DoorbellConfirm.tla`
after confirming that every TLA+ action, invariant, and fuzz assertion still accurately describes the
code at the new commit (or after updating them with `/maintain-formal-verification-skill`).

## Properties and Harms (Plain English)

### TLA+ Safety Invariants

1. **Never erase a user draft (`NeverEraseUserDraft`)**
   - *Property*: `SendKeys("ctrl+u")` (`eraseIfOurs`) never arrives while the terminal input box holds text typed by the user, across both crash-leftover cleanup (`clearLeftover`) and unconfirmed-write cleanup (`confirm` -> `DecideConfirm` -> `eraseIfOurs`), including when the user types between `confirm`'s timeout capture and `eraseIfOurs`'s immediate pre-erase capture (`pre_erase_timeout`).
   - *Harm if broken*: Unsent human work in the agent's prompt box is silently wiped out.
   - *External Rex server boundary*: Holds across all in-adapter steps in `DoorbellConfirm.cfg` (`AllowUserEditDuringErase = FALSE`, which still allows user typing in `pre_erase_timeout`). Because Rex's server API exposes `com.superlogical.terminal.format` (`CaptureVT`) and `block.event` (`SendKeys`) as separate stateless RPCs with no atomic compare-and-erase or screen-generation precondition, a user keystroke arriving in the residual IPC gap *after* `eraseIfOurs`'s `CaptureVT` returns and *before* `SendKeys("ctrl+u")` lands cannot be fenced inside `rex-amq-adapter`; `DoorbellConfirmUnfencedErase.cfg` (`--unfenced-erase`) keeps this external gap explicit and testable.

2. **No false Accepted while our doorbell remains in the box (`NoFalseAcceptedWhileOursInBox`)**
   - *Property*: `Inject` never reports `Accepted` while our doorbell text is still sitting unsubmitted in the input box, even under frozen OSC `working`, a competing turn advancing `TurnRecord.Seq`, a same-sequence working heartbeat (`EventPostTool`), a competing OSC `idle -> working` rise, concurrent mailbox drain (`Accepted/nothing_unread`), a late box clear before `eraseIfOurs`, or a `CaptureVT` error.
   - *Harm if broken*: `amq wake` stops retrying an undelivered cohort, silently stranding unread mail while the doorbell sits unsent in the prompt box.

3. **Pending marker survives crashes and I/O failures while our doorbell is in the box (`PendingPreservedWhileOursInBox`)**
   - *Property*: Whenever our doorbell sits unsubmitted in the input box, `Store.Pending` remains recorded until submission is confirmed, `eraseIfOurs` observes the doorbell gone, or `ctrl+u` erasure is verified by a follow-up `CaptureVT`.
   - *Harm if broken*: After an injector crash or capture/erase error, the next attempt forgets which text is ours and permanently defers on its own stale doorbell as if it were a user draft.

4. **Turn ledger sequence never regresses (`TurnSeqMonotonic`)**
   - *Property*: Within a live incarnation, `TurnRecord.Seq` never decreases across explicit turn opens (`recordTurn`), same-sequence working heartbeats (`EventPostTool`), and delayed `PaneTitle` idle-heal callbacks (`healTurnIdleCAS`).
   - *Harm if broken*: A stale callback overwrites a newer turn's state or breaks causal `PostTurnSeq > PreTurnSeq` confirmation.

5. **Watchdog never alarms on fresh backed work (`WatchdogRespectsBackedWorking`)**
   - *Property*: `core.Stuck` never reports a peer (worker or stealth) stuck on a streak of backed `CodeAgentWorking` deferrals while `TurnWorking` is within `Profile.MaxQuiet`.
   - *Harm if broken*: The orchestrator or user desktop is spammed with false stuck alerts during ordinary long-running tool calls.

### TLA+ Temporal Liveness Properties (Under Fairness)

6. **No permanent silent starvation under frozen OSC working (`NoSilentStarvationUnderFrozenOSC` / `NoPermanentSilentStarvation`)**
   - *Property*: Whenever unread mail waits and OSC 7501 stays frozen at `working` (whether the turn ledger is absent, from a dead incarnation, stuck quiet in `TurnWorking` past `MaxQuiet`, or settled in `TurnIdle` on `agy` or `codex`, and whether deferrals repeat one code or alternate across non-working deferral codes), the mail eventually resolves for **both** supervised non-stealth workers (`role = "worker"`) and Stealth/unsupervised handles (`role = "stealth"`, `narrator` / `personal` / `consultant`): drained concurrently, legitimately `Accepted` (including `Accepted/nothing_unread`), or surfaced via Watchdog / `watchStuckDelivery`.
   - *Harm if broken*: Mail stalls forever in silence (`antigravity-cli#1915` / frozen external status), leaving the peer or stealth assistant idle and nobody notified.

### Go Native Fuzz Invariants (`internal/detect/fuzz_test.go`)

7. **Evaluator panic-freedom and verdict consistency (`FuzzEvaluateNoPanic`)**
   - *Property*: Arbitrary raw VT/ANSI/UTF-8 bytes never panic `detect.Evaluate` or `detect.PlainText` for any harness, and a `Verdict` is self-consistent (`OursInBox` only on a draft with an expected doorbell).
   - *Harm if broken*: Malformed terminal output crashes the injector or yields a verdict no consumer can trust.

8. **User drafts are never misclassified as `BoxEmpty` (`FuzzDraftNeverBoxEmpty`, `FuzzShellPromptEmptyRejectsDrafts`)**
   - *Property*: Non-blank user drafts in any supported harness box (with non-dim, non-hint styling) or after a recognized shell prompt are never classified as empty and never match a distinct doorbell as `OursInBox`.
   - *Harm if broken*: The injector types a doorbell + Enter over the user's half-written prompt or shell command.

9. **Active Claude permission countdown dialogs are never misclassified as `BoxEmpty` (`FuzzCountdownNeverBoxEmpty`)**
   - *Property*: A screen with an active bottom-anchored Claude Code self-denying permission countdown (the `claude.permission_countdown` dialog) is never classified as `BoxEmpty`, even when an empty ruled box sits earlier in scrollback, and `core.AssessActivity` blocks `DecideWrite` even when OSC 7501 is absent or stale at-rest.
   - *Harm if broken*: If OSC `blocked` is absent or delayed, the injector treats the dialog as an empty prompt and sends Enter into the highlighted `1. Yes` option, auto-approving an unattended dangerous action.

10. **Only the renderer's own wrap of the doorbell is ours (`FuzzARespacedDoorbellIsNeverOurs`, `FuzzOnlyTheRenderersWrapIsOurs`)**
   - *Property*: The doorbell laid out by a renderer of known geometry at any box width is ours under that geometry; a copy respaced, re-broken early where the next word fits, broken inside a word that fits a row, given a trailing blank row, a space typed inside a word, or newlines where a narrower box wraps, is ours neither under that geometry nor under a profile whose geometry is unmeasured (`wrap_margin`, long-word start), where a layout is ours only when every plausible geometry draws it the same.
   - *Harm if broken*: `eraseIfOurs` sends `ctrl+u` over a draft the user edited.

## How to Run

### 1. Run the TLA+ safety and liveness model checks

Run the default in-adapter suite (`DoorbellConfirm.cfg` with `Roles = {"worker", "stealth"}`, `DoorbellConfirmStealth.cfg`, and `DoorbellConfirmChart.cfg`):

```bash
./formal/doorbell-confirm/check.sh
```

Reproduce the documented external Rex server RPC gap (`AllowUserEditDuringErase = TRUE`, expected to fail `NeverEraseUserDraft` until Rex provides an atomic compare-and-erase RPC):

```bash
./formal/doorbell-confirm/check.sh --unfenced-erase
```

Run any single config directly:

```bash
./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmStealth.cfg
```

Every invocation uses a temporary `-metadir` that is removed on exit, leaving the working tree clean.

### 2. Inspect TLC results and draw statecharts with `/statechart`

Use the `/statechart` skill whenever TLC reports an invariant or temporal violation, or when you want
to render the passing statechart diagram:

- **On a failure**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with the
  failing config (for example `DoorbellConfirmUnfencedErase.cfg` or a broken config) and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to get the shortest counterexample path in plain English.
- **On a pass**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with
  `formal/doorbell-confirm/DoorbellConfirmChart.cfg` and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to render the complete passing Mermaid statechart.

### 3. Run the `internal/detect` Go native fuzz suite

Run the seed corpus with the race detector:

```bash
go test -race -v ./internal/detect -run '^Fuzz'
```

Run bounded fuzzing across every `Fuzz*` target:

```bash
for fn in $(go test -list '^Fuzz' ./internal/detect | grep '^Fuzz'); do
  go test ./internal/detect -run='^$' -fuzz="^${fn}\$" -fuzztime=3s || exit 1
done
```

Check `formal/doorbell-confirm/FINDINGS.md` for resolved finding records and external Rex protocol assumptions.

## Interpreting Failures: Real Bug vs. Modeling Error

When a check fails, do **not** weaken the property to make it pass:

1. **Read the trace in code terms**: use `/statechart` to get the shortest numbered step sequence for
   TLA+ failures, or inspect the failing input reported by `go test -fuzz`.
2. **Replay against the real Go code**: map each step in the trace to the exact `file:line` in
   `internal/core/`, `internal/app/`, `internal/store/`, or `internal/detect/`, and run a
   race-enabled Go reproducer against the real functions.
   - If the real Go code reproduces the bad outcome, you found a **real product bug**. Keep the
     property intact, record the counterexample, `file:line`, and harm in
     `formal/doorbell-confirm/FINDINGS.md`, and escalate or fix the product code under authorization.
   - If a step in the TLA+ trace is impossible in the real Go code (for example, a guard in Go was
     omitted in TLA+), it is a **modeling error**. Tighten the TLA+ action to match the real Go
     guard, cite the `file:line` comment, and rerun `./formal/doorbell-confirm/check.sh`.
   - If an intended code change altered the protocol (for example, a new confirmation edge, a
     server-side Rex compare-and-clear primitive, or escalation routing changes), update
     `DoorbellConfirm.tla`, its configs, `DoorbellConfirm.view.mjs`, and this skill using
     `/maintain-formal-verification-skill`, prove the updated check still catches a scratch break,
     and then advance the sync commit.

## Bounds, Assumptions, and Out of Scope

- **Model bounds**:
  - Single handle / single block (cross-block lease migration and `LockInject` mutual exclusion are
    covered by Slice 2's adopt/lease verification and `internal/app/inject_lease_test.go`).
  - `Profiles = {"agy", "codex"}` (`agy` exercises `OSCWorkingIsTurn = false` + `PaneTitle` CAS heal;
    `codex` exercises `OSCWorkingIsTurn = true`, which also represents `claude` and `pi`'s OSC rule).
  - `OSCModes = {"normal", "frozen_working", "absent"}`.
  - `Roles = {"worker", "stealth"}` in `DoorbellConfirm.cfg` (verifies both supervised non-stealth
    Epic peers and Stealth/unsupervised roles `personal` / `consultant`).
  - `AllowUserEditDuringErase = FALSE` in `DoorbellConfirm.cfg`, `DoorbellConfirmStealth.cfg`, and
    `DoorbellConfirmChart.cfg` (still allows user typing in `pre_erase_timeout` between `confirm`'s
    timeout capture and `eraseIfOurs`'s pre-erase capture; assumes user quiescence only across the
    residual external Rex `CaptureVT -> SendKeys("ctrl+u")` IPC gap). `AllowUserEditDuringErase = TRUE`
    in `DoorbellConfirmUnfencedErase.cfg` models that external Rex RPC gap directly.
  - `MaxSeq = 2` (covers Turn 0 -> Turn 1 -> Turn 2, competing turns, same-sequence `EventPostTool`
    heartbeats at `MaxSeq`, and stale `PaneTitle` CAS); `MaxSeq = 1` in `DoorbellConfirmChart.cfg`
    to stay under the 500-state chart budget.
  - `MaxFaults = 2` (any combination of up to 2 crashes, capture/write/erase/inbox/state/report failures,
    same-sequence heartbeats, async user draft edits, or normal-OSC flips per trace).
- **Fairness assumptions for liveness (`DoorbellConfirm.cfg`, `DoorbellConfirmStealth.cfg`)**:
  - Weak fairness holds on progress-making protocol steps (`InjClearLeftoverCapture`,
    `InjEraseSendKeys`, `InjEraseVerify`, `InjAssessReady`, `InjAdmitEmpty`, `InjAdmitNonEmpty`,
    `InjSetPending`, `InjWriteBoundaryAbort`, `InjWriteDoorbell`, `InjConfirmPoll*`,
    `InjConfirmTimeoutCapture`, `InjPreEraseTimeoutCapture`, `QuietTimeoutMaxQuiet`,
    `ClockAdvanceStuckFor`, `WatchdogReport`).
  - Liveness holds for both supervised non-stealth participants (`role = "worker"`) and Stealth /
    unsupervised handles (`role = "stealth"`) assuming escalation persistence/delivery eventually
    succeeds (`WatchdogReportFail` is bounded by `MaxFaults`). `MailboxDrain` is not fair (liveness
    holds even when mail is never drained independently).
  - Environmental disturbances (crashes, transient Rex/inbox/state/notification errors, spontaneous user
    typing, normal-OSC flapping, same-sequence heartbeats) are finite per trace (`MaxFaults`).
- **Explicitly out of scope**:
  - Passive-only (`--notify passive`, non-urgent) unread mail: `DoorbellConfirm.tla`'s `unread` variable abstracts **wake-eligible** admitted unread mail (`len(e.wakeEligible(rec, unread)) > 0` at `internal/app/inject.go:130-137`). Passive-only unread mail maps to `unread = FALSE` (`InjAdmitEmpty` -> `Accepted/nothing_unread` with no `Pending` or PTY write) and is intentionally excluded from doorbell/watchdog wakeup liveness (covered by Go tests `TestPassiveMailDoesNotBlockStopOrWakeIdleOrInject` and `TestPersonalFailoverPreservesPassiveNotify`). When `admitWithHeld` holds any waking reminder candidate during parent `Env.post` settlement (alone or in a mixed cohort with other admitted waking mail), `Inject` returns `Deferred/reminder_settling` at `internal/app/inject.go:121-129` with no `Pending` or PTY write (same transition shape as `InjAdmitFail`, enabled regardless of `unread`, bounded by live `SenderPID` and `pendingReminderGrace`, covered by `TestInFlightWakingReminderDefersInjectUntilSettledThenRingsDoorbell`).
  - Pre-write user typing during the `assessActivity(FullScreen)` -> `admit()` -> `assessActivity(NoScreen)` -> `Rex.Write` window (separate from the `ctrl+u` erase race captured by Finding 2).
  - Residual external Rex IPC race between `eraseIfOurs`'s `CaptureVT` returning and `SendKeys("ctrl+u")` arriving at the Rex server (explicitly tracked in `DoorbellConfirmUnfencedErase.cfg` and `FINDINGS.md`).
  - Multi-block layout recovery (`DetachBlock` -> `ResizeBlock` -> `MoveBlock` overflow placement
    episodes in `internal/app/watchdog.go`); `WatchdogReport` models the `core.Stuck` gate,
    role escalation eligibility, and notification/episode persistence.
  - Claude Code background-job supervisor (`SignalSupervisor`) and `internal/app/blocked.go`'s
    separate `AwaitingUser` reporting loop.
  - `amq wake` backoff scheduling and disk/filesystem corruption outside `WriteAtomic`.
