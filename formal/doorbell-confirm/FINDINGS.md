# Formal & Fuzz Verification Findings (`feat/s3-formal-doorbell-screen`)

Sync commit audited: `f7382c1505acc9a7f3ee5de73959371fe91d3a10`

## Summary

- **Go native fuzz suite (`internal/screen/fuzz_test.go`)**: **1 real product bug found** (Finding 1).
- **TLA+ unconstrained baseline (`formal/doorbell-confirm/DoorbellConfirm.cfg`, `DoorbellConfirmStealth.cfg`)**: **2 real baseline concurrency / liveness findings found** when modeled at Go's true RPC and role boundaries (Findings 2 and 3).
- **TLA+ scoped verification (`formal/doorbell-confirm/DoorbellConfirmScoped.cfg`, `DoorbellConfirmChart.cfg`)**: **All 6 safety invariants and both temporal liveness properties pass** across 273,895 distinct states (1,044,547 generated) under explicit assumptions: supervised non-stealth peers (`Roles = {"worker"}`), eventually succeeding watchdog notification, and a quiescent user across the `CaptureVT -> SendKeys("ctrl+u")` RPC gap (`AllowUserEditDuringErase = FALSE`).

All 3 baseline findings remain unpatched in Slice 3 per contract Boundaries (fixing product code is Reserved; properties and models are kept unweakened).

---

## Finding 1: Active Claude Self-Denying Permission Countdown Dialog Misclassified as `BoxEmpty` When an Empty Prompt Box Exists Earlier in Scrollback

- **Severity**: High (safety — risk of auto-approving an unattended permission dialog with Enter)
- **Status**: Open (Reserved product fix; fuzz invariant intentionally unweakened)
- **Locations**:
  - `internal/screen/promptbox.go:426-448` (`ruledBox`)
  - `internal/screen/inspect.go:47-68` (`Inspect`)
  - `internal/screen/trust.go:40-45` (`TrustScreen` — same scrollback shadow affects trust dialogs below a scrollback empty box)
  - Downstream impact: `internal/core/activity.go:231-340` (`AssessActivity`) and `internal/core/inject.go:114-154` (`DecideWrite`)

### Counterexample / Crashing Inputs

Reproduced by `go test -race -v ./internal/screen -run '^Fuzz'` on unmodified `HEAD`:

1. **Minimal synthetic VT input** (`FuzzInspectAndParsersNoPanic/seed#5` and `FuzzCountdownNeverBoxEmpty/seed#2`):
   ```go
   rule := strings.Repeat("─", 40)
   vt := rule + "\n❯ \n" + rule + "\n" +
       "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" +
       "⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\n" +
       "Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
   ```
2. **Existing repo fixture combination** (`FuzzCountdownNeverBoxEmpty/seed#3`, directly matching `"box in the scrollback"` in `internal/screen/screen_test.go:331-332`):
   - `testdata/claude-empty.ansi` + `"\n"` + the Claude countdown dialog above.

On both inputs, `screen.Inspect("claude", vt)` returns `Box == screen.BoxEmpty` (and `screen.Check("claude", vt) == screen.Empty`) alongside `SelfDenyingCountdown == true` and `TrustPhrase == ""`.

### Root Cause

1. `ruledBox` (`internal/screen/promptbox.go:426-448`) scans backwards for the last `❯` line immediately preceded by `isTopBorder` and closed by `isRule`. When an active Claude Code permission dialog sits at the bottom of the screen, its highlighted option `❯ 1. Yes` is preceded by `Do you want to proceed?` (not a horizontal rule), so `ruledBox` skips the dialog and continues walking backwards into scrollback/transcript, matching an older empty ruled box and returning `("", true)` (`BoxEmpty`).
   - By contrast, Codex (`internal/screen/promptbox.go:299-313`) scans for the last `›` unconditionally, so `› 1. Yes` masks any earlier empty `›` box as `BoxDraft`.
2. `Inspect` (`internal/screen/inspect.go:47-68`) computes `s.Box` via `boxText` first and `s.SelfDenyingCountdown` via `selfDenyingCountdownFromPlain` last without reconciling them. Even though `selfDenyingCountdownFromPlain` (`internal/screen/countdown.go:63, 90-97`) proves no interactive prompt exists below `Esc to cancel`, `Inspect` still returns `s.Box = BoxEmpty` alongside `s.SelfDenyingCountdown = true`.
3. For the same reason, if an earlier empty Claude ruled box sits in scrollback above a live trust/MCP approval dialog, `s.Box == BoxEmpty` suppresses `TrustPhrase` (`internal/screen/inspect.go:64`, `internal/screen/trust.go:41`).

### Harm

In `internal/core/activity.go:231-340` (`AssessActivity`), `ev.Surface.SelfDenyingCountdown` is only read inside `if ext.State == StateBlocked` (`L261-279`). Whenever OSC 7501 is absent (`StateAbsent` / `no_signal`) or stale at-rest (`StateIdle`/`StateDone`/`TurnIdle`), `AssessActivity` sees `TrustPhrase == ""` and `Box == BoxEmpty`, returning `AtPrompt{Box: BoxEmpty}` (or `Unknown{Why: "no_signal", Box: BoxEmpty}`). `core.DecideWrite` (`internal/core/inject.go:130-154`) then returns `ok = true`, causing `Env.inject` to paste the doorbell plus `\r` (`Enter`) straight into the live Claude permission dialog where `❯ 1. Yes` is preselected — **auto-approving an unattended dangerous command (such as `rm -rf`)**.

### Suggested Fix Direction (Reserved — Not Applied in Slice 3)

- In `internal/screen/promptbox.go` (`ruledBox`), verify that no interactive dialog/menu lines appear below the box's bottom rule `end`.
- In `internal/screen/inspect.go` (`Inspect`), when `s.SelfDenyingCountdown` is true (a live bottom-anchored permission dialog), never report `s.Box = BoxEmpty` (downgrade to `BoxMissing` and re-evaluate `TrustPhrase` without empty-box suppression).

---

## Finding 2: Unprotected `CaptureVT` -> `SendKeys("ctrl+u")` TOCTOU Window Can Erase a User Draft (`NeverEraseUserDraft` Violated)

- **Severity**: Medium-High (safety — unsent user text wiped by leftover/timeout cleanup)
- **Status**: Open (Reserved product/architecture decision; faithfully exposed by unconstrained `DoorbellConfirm.cfg`)
- **Locations**:
  - `internal/app/inject.go:240-245` (`clearLeftover` `CaptureVT` + `screen.BoxHolds`) -> `internal/app/inject.go:256-267` (`erase` `SendKeys("ctrl+u")` + verify `CaptureVT`)
  - `internal/app/inject.go:335-345` (`confirm` timeout `inspectSurface` -> `DecideConfirm` -> `erase` `SendKeys("ctrl+u")`)

### Counterexample (TLC & `/statechart` on `DoorbellConfirm.cfg`)

Reproduced by `./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirm.cfg` (exit 12, `Invariant NeverEraseUserDraft is violated`) and `/statechart`:

```text
0. Ready at prompt
1. ready: check inbox admission: Pending write boundary
2. admitted unread mail: Pending write boundary
3. record pending doorbell: Pending write boundary
4. paste doorbell + Enter: Confirming (doorbell in box)
5. timeout: schedule erase of ours: Erasing leftover doorbell     (InjConfirmTimeoutCapture sees box="ours")
6. user types draft: Erasing leftover doorbell                   (UserTypesDraft replaces box with "user_draft")
7. send ctrl+u (erases user draft): User draft erased            (InjEraseSendKeys arrives at box="user_draft")
```

An analogous path exists through `clearLeftover`: after a prior write/crash leaves `Pending` set and `box = "ours"`, `InjClearLeftoverCapture` (`inject.go:240-244`) sees `BoxHolds(pending) == true`, the user replaces the box with a draft before `SendKeys("ctrl+u")` (`inject.go:257`) arrives, and `ctrl+u` wipes the user draft. In Round 1 review, `codex-26` also reproduced this directly in a race-enabled Go probe through `Env.Inject` with deterministic fake-terminal scheduling: `Env.Inject` erased the draft and subsequently returned `Accepted`.

### Root Cause & Harm

`Rex.CaptureVT` and `Rex.SendKeys("ctrl+u")` are separate RPCs with no atomic compare-and-erase guard on the box content at keypress. When a user edits the prompt box between the capture classification and the `ctrl+u` delivery, the injector erases unsent user work instead of our leftover doorbell.

### Suggested Fix / Mitigation Direction (Reserved — Not Applied in Slice 3)

- Either add an atomic compare-and-clear primitive or screen-generation fence in Rex (`SendKeysIfScreenUnchanged`), or explicitly accept and bound the physical PTY TOCTOU risk in product documentation while keeping `DoorbellConfirmScoped.cfg` (`AllowUserEditDuringErase = FALSE`) as the software-decision verification gate.

---

## Finding 3: Stealth Roles (`narrator` / `personal`) and Unsupervised Handles Starve Silently Under Frozen OSC Working (`NoSilentStarvationUnderFrozenOSC` Violated)

- **Severity**: Medium (liveness — permanent silent mail starvation under frozen OSC `working` for stealth/unsupervised handles)
- **Status**: Open (Reserved product/architecture decision; faithfully exposed by `DoorbellConfirmStealth.cfg` and `DoorbellConfirm.cfg`)
- **Locations**:
  - `internal/app/watchdog.go:43-58` (`Env.watchdog` skips `!s.holds(r) || core.Stealth(r.Role)`)
  - `internal/core/gateway.go:40` (`Stealth(role)` returns `true` for `narrator` and `personal`)
  - `internal/core/inject.go:116-120` (`DecideWrite` returns `Deferred / working_unconfirmed`)
  - `internal/core/watchdog.go:49-58` (`core.Stuck` returns `true`, but `watchPeer` is never invoked for stealth/unsupervised handles)

### Counterexample (TLC & `/statechart` on `DoorbellConfirmStealth.cfg`)

Reproduced by `./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmStealth.cfg` (exit 13, `Temporal properties were violated: NoSilentStarvationUnderFrozenOSC, NoPermanentSilentStarvation`) and `/statechart`:

- **Case A (missing turn ledger, frozen OSC working — matches `codex-26`'s Go probe on a live `narrator`)**:
  - Unread admitted mail waits for a live stealth agent (`role = "stealth"`), `turnPhase = "absent"`, `oscWorking = TRUE` (`frozen_working`).
  - Every `Inject` attempt defers with `working_unconfirmed`; `StuckFor` elapses (`core.Stuck == true`), yet `Env.watchdog` skips `core.Stealth(r.Role)` forever. Mail stays unread with zero watchdog alerts.
- **Case B (settled turn, frozen OSC working, unsubmitted doorbell loop — 19-step lasso found by TLC on `DoorbellConfirmStealth.cfg`)**:
  - `Ready at prompt -> Pending write boundary -> Confirming (doorbell in box) -> Erasing leftover doorbell -> Ready at prompt` repeats indefinitely with `Deferred / not_submitted`, `StuckFor` elapsed, and no watchdog escalation because the handle is stealth.

### Harm

A `narrator` or `personal` agent (or any handle outside a supervised orchestrator session) whose OSC 7501 status freezes at `working` without a live hook turn ledger (or with repeatedly unsubmitted doorbells / `stale_quiet` turns) defers silently forever with no orchestrator or desktop escalation.

### Suggested Fix / Mitigation Direction (Reserved — Not Applied in Slice 3)

- Either extend a non-intrusive stuck-delivery desktop/hub alert path for `Stealth` (`narrator` / `personal`) handles (without exposing them as ordinary session mates), or document explicitly that frozen-OSC liveness escalation applies only to supervised non-stealth Epic members (`DoorbellConfirmScoped.cfg`, `Roles = {"worker"}`).
