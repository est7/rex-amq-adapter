# Formal & Fuzz Verification Findings (`feat/s3-formal-doorbell-screen`)

Sync commit audited: `f7382c1505acc9a7f3ee5de73959371fe91d3a10`

## Summary

- **TLA+ model (`formal/doorbell-confirm/DoorbellConfirm.tla`)**: **No product defects found.**
  All 6 safety invariants (`TypeOK`, `NeverEraseUserDraft`, `NoFalseAcceptedWhileOursInBox`,
  `PendingPreservedWhileOursInBox`, `TurnSeqMonotonic`, `WatchdogRespectsBackedWorking`) and both
  temporal liveness properties (`NoSilentStarvationUnderFrozenOSC`, `NoPermanentSilentStarvation`)
  hold across 71,687 distinct states (311,455 generated) in `DoorbellConfirm.cfg` and 472 distinct
  states in `DoorbellConfirmChart.cfg`.
- **Go native fuzz suite (`internal/screen/fuzz_test.go`)**: **1 genuine product bug found**
  in `internal/screen` (reproduced deterministically on both a minimal synthetic capture and an
  existing repo fixture combination from `internal/screen/screen_test.go:332`).

---

## Finding 1: Active Claude Self-Denying Permission Countdown Dialog Misclassified as `BoxEmpty` When an Empty Prompt Box Exists Earlier in Scrollback

- **Severity**: High (safety — risk of auto-approving an unattended permission dialog with Enter)
- **Status**: Open (product fixes are reserved per Slice 3 boundaries; property intentionally kept unweakened)
- **Locations**:
  - `internal/screen/promptbox.go:426-448` (`ruledBox`)
  - `internal/screen/inspect.go:47-68` (`Inspect`)
  - `internal/screen/trust.go:40-45` (`TrustScreen` — same scrollback shadow affects trust dialogs below a scrollback empty box)
  - Downstream impact: `internal/core/activity.go:231-340` (`AssessActivity`) and `internal/core/inject.go:114-154` (`DecideWrite`)

### Counterexample / Crashing Inputs

Reproduced by `go test -race -v ./internal/screen -run '^Fuzz'` on:

1. **Minimal synthetic VT input** (`FuzzInspectAndParsersNoPanic/seed#5` and `FuzzCountdownNeverBoxEmpty/seed#2`):
   ```text
   ────────────────────────────────────────
   ❯ 
   ────────────────────────────────────────
   ╌╌╌╌
   │ rm -rf /tmp/x
   ╌╌╌╌
   ⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session
   Do you want to proceed?
   ❯ 1. Yes
     2. No
   Esc to cancel · Tab to amend
   ```
2. **Existing repo fixture combination** (`FuzzCountdownNeverBoxEmpty/seed#3`, directly matching `"box in the scrollback"` in `internal/screen/screen_test.go:331-332`):
   - `testdata/claude-empty.ansi` + `"\n"` + the Claude countdown dialog above.

On both inputs, `screen.Inspect("claude", vt)` returns:

- `Box == screen.BoxEmpty` (and `screen.Check("claude", vt) == screen.Empty`)
- `SelfDenyingCountdown == true`
- `TrustPhrase == ""`

### Root Cause

1. `ruledBox` (`internal/screen/promptbox.go:426-448`) scans backwards for the last `❯` line immediately preceded by `isTopBorder` and closed by `isRule`. When an active Claude Code permission dialog is at the bottom of the screen, its highlighted option `❯ 1. Yes` is preceded by `Do you want to proceed?` (not a horizontal rule), so `ruledBox` skips the dialog and continues walking backwards into scrollback/transcript, matching an older empty `───\n❯ \n───` box and returning `("", true)` (`BoxEmpty`).
   - By contrast, Codex (`internal/screen/promptbox.go:299-313`) scans for the last `›` unconditionally, so `› 1. Yes` masks any earlier empty `› ` box as `BoxDraft`.
2. `Inspect` (`internal/screen/inspect.go:47-68`) computes `s.Box` via `boxText` first and `s.SelfDenyingCountdown` via `selfDenyingCountdownFromPlain` last without reconciling them. Even though `selfDenyingCountdownFromPlain` (`internal/screen/countdown.go:63, 90-97`) proves that no interactive prompt exists below `Esc to cancel` (meaning the dialog is anchored at the bottom of the screen and any matched `BoxEmpty` must lie above it in scrollback), `Inspect` still returns `s.Box = BoxEmpty` alongside `s.SelfDenyingCountdown = true`.
3. For the exact same reason, if an earlier empty Claude ruled box sits in scrollback above a live trust/MCP approval dialog, `s.Box == BoxEmpty` suppresses `TrustPhrase` (`internal/screen/inspect.go:64`, `internal/screen/trust.go:41`).

### Harm

In `internal/core/activity.go:231-340` (`AssessActivity`), `ev.Surface.SelfDenyingCountdown` is only read inside `if ext.State == StateBlocked` (`L261-279`). Whenever OSC 7501 is absent (`StateAbsent` / `no_signal`) or stale at-rest (`StateIdle`/`StateDone`/`TurnIdle`, e.g., before or without a `blocked` OSC update), `AssessActivity` sees `TrustPhrase == ""` and `Box == BoxEmpty` and returns `AtPrompt{Box: BoxEmpty}` (or `Unknown{Why: "no_signal", Box: BoxEmpty}`). `core.DecideWrite` (`internal/core/inject.go:130-154`) then returns `ok = true`, causing `Env.inject` to paste the doorbell plus `\r` (`Enter`) straight into the live Claude permission dialog where `❯ 1. Yes` is preselected — **auto-approving an unattended dangerous command (such as `rm -rf`)**.

### Suggested Fix Direction (Reserved — Not Applied in Slice 3)

- In `internal/screen/promptbox.go` (`ruledBox`), verify that no interactive dialog/menu lines (`interactive(l)` or dialog footer) appear below the box's bottom rule `end` (or require the matched box to sit near the bottom chrome rather than above a live dialog).
- In `internal/screen/inspect.go` (`Inspect`), when `s.SelfDenyingCountdown` is true (a live bottom-anchored permission dialog), never report `s.Box = BoxEmpty` (downgrade to `BoxMissing` and re-evaluate `TrustPhrase` without empty-box suppression).
