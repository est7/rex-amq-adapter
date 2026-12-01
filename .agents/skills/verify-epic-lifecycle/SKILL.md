---
name: verify-epic-lifecycle
description: >
  Formally verify rex-amq-adapter's Epic lifecycle protocol (Open / HandBack / Revive / Close
  and --op-id recovery) with TLA+ / TLC, and verify repository-wide flock lock-order DAG
  acyclicity with TestFlockLockOrderAcyclic. Use whenever editing Epic lifecycle state
  transitions, op-id reconciliation, hand-back numbering, close/revive locking, or any
  fsutil.Flock / FlockShared / FlockDir call site.
---

# Verify Epic Lifecycle & Flock Lock-Order DAG

This project-local verification skill guards two high-cost concurrency and crash-recovery surfaces in `rex-amq-adapter`:

1. **Epic lifecycle state machine & crash recovery** (`formal/epic-lifecycle/EpicLifecycle.tla`), checked exhaustively with TLA+ / TLC.
2. **Repository-wide flock lock-acquisition order** (`internal/app/lock_order_test.go`), checked directly on production Go AST + `go/types` without external dependencies.

## Coverage & Sync Record

- **Sync commit**: `f7382c1505acc9a7f3ee5de73959371fe91d3a10`
- **Covered Epic lifecycle files & functions**:
  - `internal/store/epic_lifecycle.go`: `EpicLifecycle`, `EpicLifecycle.Advance`, `NoteHandBack`, `NoteHandBackOp`, `LatestHandBack`, `HandBackRef.Accepts`, `EpicOpRecord`, `EpicOpRecord.Advance`, `PutEpicOp`, `DeleteEpicOp`, `EpicOps`, `LockEpicLifecycle`
  - `internal/app/epic.go`: `OpenEpicFor`, `newEpicSession`, `linkEpic`
  - `internal/app/epic_lifecycle.go`: `advanceEpic`, `lockedAdvanceEpic`, `reconcileOpen`, `dropUnstartedOp`, `adoptCreated`, `finishClose`, `mergeLinks`
  - `internal/app/handback.go`: `RecordHandBackWith`, `recordHandBack`, `storeHandBack`
  - `internal/app/close.go`: `CloseEpicFor`, `closeEpic`, `closeTarget`, `closedAlready`, `replayClose`
  - `internal/app/revive.go`: `ReviveEpic`, `launchRevived`, `dropPendingRevives`
- **Covered lock-order surface**:
  - Every non-test `.go` file under `cmd/` and `internal/`, including all 20 production `fsutil.Flock` / `fsutil.FlockShared` / `fsutil.FlockDir` call sites across 19 logical lock domains (plus guards rejecting direct `syscall.Flock` / `unix.Flock` outside `internal/fsutil`, escaped `fsutil.Flock*` function-value aliases across typed and build-tagged files including interpreted and raw imports, unresolved indirect calls returning `func()`, unresolved calls inside returned lock-cleanup closures, and untransferred live locks escaping a function).

Before relying on a pass, check whether covered files changed since the sync commit:

```sh
git diff f7382c1505acc9a7f3ee5de73959371fe91d3a10 -- \
  internal/store/epic_lifecycle.go \
  internal/app/epic.go \
  internal/app/epic_lifecycle.go \
  internal/app/handback.go \
  internal/app/close.go \
  internal/app/revive.go
```

If any of those files changed, inspect the diff and confirm that `formal/epic-lifecycle/EpicLifecycle.tla` still models every indivisible Go step and crash window faithfully. Move the sync commit forward **only** after confirming the model describes the code at the new commit.

## Properties & Harms (Plain English)

| Property | What it guarantees | Harm if broken |
| --- | --- | --- |
| `MonotonicAndClosedIrreversible` | An Epic moves forward only (`partial_start` → `opened` → `hand_back` → `closed`), and once `closed` it stays `closed` forever. | A late adoption or hand-back reopens a closed Epic, resurrecting tombstoned state or permitting revive on a dead session. |
| `CloseOpImpliesClosedTombstone` | A keyed close `--op-id` is never marked `closed` before `lifecycle.json` is durably `closed`. | `replayClose` returns early as "already closed" while `lifecycle.json` is still open, leaving the Epic un-closed and revivable. |
| `AtMostOneSessionPerOpenOp` | One `epic open --op-id` creates at most one Rex session across crashes, timeouts, and retries. | Retrying an open `--op-id` spawns a duplicate Rex session and duplicate unattended agents running the same goal concurrently. |
| `HandBackSafety` | `NoteHandBack` never panics on a `Seq → Digest` mismatch; each `Seq` keeps its digest forever; each hand-back `--op-id` binds to one `Seq`; replacing `hand-back.json` never drops an unbackfilled report. | A retry crashes the lead's hand-back command with a panic, silently overwrites an earlier report, or binds one `--op-id` to two different reports. |
| `CloseReviveMutualExclusion` | Close and Revive never overlap in their lock-protected sections, and Revive never launches agents into a closed or killed session. | Revive types resume commands into a session being killed or already closed, leaking orphan processes or reviving a closed Epic. |
| `ClosedLinksPreserved` | Every Hub/personal link effective when `finishClose` enters its unlink phase is preserved in `lifecycle.json`'s `ClosedLinks`. | After a mid-unlink crash and retry, the closed tombstone loses its grants and `epic list --include-closed` permanently denies archive access. |
| `TestFlockLockOrderAcyclic` | Every production `fsutil.Flock*` call site is classified into a lock domain and all nested `L_outer → L_inner` lock edges form a strict DAG (no self-deadlock and no multi-lock cycle). | Concurrent hooks, watchers, or Epic commands deadlock permanently on non-reentrant POSIX `flock`. |

## Current Known Findings at Sync Commit

At sync commit `f7382c1505acc9a7f3ee5de73959371fe91d3a10`, `./formal/epic-lifecycle/check.sh` **intentionally fails** on two genuine product bugs that were confirmed and reproduced against the real Go code in `internal/app`:

1. **`AtMostOneSessionPerOpenOp` (Finding 1)**: If `OpenEpicFor` creates a Rex session and writes `policy.json`, then crashes before writing `EpicOp(PartialStart)`, a non-personal operator can close that session via `hasPolicy && p.Epic()`, after which retrying the same `--op-id` sees `len(fresh) == 0` in `adoptCreated` and creates a second Rex session.
2. **`ClosedLinksPreserved` (Finding 2)**: When `lifecycle.json` does not yet exist (`hasLC == false`), `finishClose` skips persisting `ClosedLinks` to `lifecycle.json` before calling `DeleteLink`. After a crash between `DeleteLink` and `advanceEpic(EpicClosed)`, another close (unkeyed or different `--op-id`) writes a `closed` tombstone with empty `ClosedLinks`, and `replayClose` does not merge `op.ClosedLinks` back in.

See `formal/epic-lifecycle/FINDINGS.md` for full shortest counterexamples, `file:line` references, Go reproduction logs, and fix directions. All other 4 TLA+ properties and `TestFlockLockOrderAcyclic` pass cleanly.

## How to Run

### 1. Run the Epic lifecycle TLA+ model check

```sh
./formal/epic-lifecycle/check.sh
```

Additional checked-in configs sharing `formal/epic-lifecycle/EpicLifecycle.tla`:

- `formal/epic-lifecycle/EpicLifecycle.cfg` (default): checks all 6 invariants over Open + `--op-id` (with separate `PutEpicOp` and `PutEpicLifecycle` writes, intervening crash windows, and independent replay pane-readiness evaluation for initial `partial_start`, `adoptCreated`, and final `opened` advancement), HandBack (`MaxSeq = 2`, 2 digests, absent-lifecycle first report, backfill & crash recovery), Revive, and Close (`--op-id` + unkeyed). Stops at Finding 1 (`AtMostOneSessionPerOpenOp`).
- `formal/epic-lifecycle/EpicLifecycleCleanInvariants.cfg`: same constants as `EpicLifecycle.cfg`, checking the 4 clean invariants + deadlock exhaustively (238,810 distinct states, ~1s).
- `formal/epic-lifecycle/EpicLifecycleMultiOpen.cfg`: all 6 invariants on 2 competing open `--op-id`s + unrelated stranger Rex sessions (`adoptCreated` ambiguity and refusal to guess). Stops at Finding 1.
- `formal/epic-lifecycle/EpicLifecycleMultiOpenCleanInvariants.cfg`: same MultiOpen + Stranger constants, checking the 4 clean invariants + deadlock exhaustively (2,929,051 distinct states, ~8s).
- `formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg`: all 6 invariants + deadlock on deeper hand-back numbering (`MaxSeq = 3`, 2 hand-back op-ids, 2 digests, single session, keyed close; 104,582 distinct states, ~1s).
- `formal/epic-lifecycle/EpicLifecycleChart.cfg`: compact 428-state single-session model checking all 6 invariants + deadlock, sized for drawing the full lifecycle statechart.

Read every TLC result with `/statechart`. When an invariant breaks, `/statechart` reports its shortest bug path in plain words (using `formal/epic-lifecycle/EpicLifecycle.view.mjs`). When all invariants pass within its state budget, `/statechart` draws the Mermaid statechart showing how the Epic moves between states.

### 2. Run the static flock lock-order DAG test

```sh
go test -race -v ./internal/app -run TestFlockLockOrderAcyclic
```

This scans all production `.go` packages under `cmd/` and `internal/`, asserts every `fsutil.Flock*` call site is registered in `knownFlockSites` in `internal/app/lock_order_test.go`, verifies zero direct `syscall.Flock` / `unix.Flock` bypasses, rejects escaped `fsutil.Flock*` function-value references (in both typed packages and build-tagged disk files with interpreted or raw string imports), unresolved indirect `func()`-returning lock calls, unresolved calls inside returned lock-cleanup closures, and untransferred/leaked live locks, extracts all interprocedural `L_outer → L_inner` edges (including return-expression lock acquisitions under live locks, interface/local-alias/returned-closure lock returners with lexically captured callbacks, separate callee acquisition effects vs. caller unlock ownership, lock-free and lock-holding callbacks, loops, and registration-time `defer` capture across mixed target sets and conditional inline closures), asserts strict DAG acyclicity, and runs 50 synthetic negative-control and precision cases across 10 subtest groups.

## Scope, Bounds, and Out of Scope

### Verified in scope

- **TLA+ model (`EpicLifecycle.tla`)**:
  - Crash points between every durable write and Rex RPC across `OpenEpicFor`, `RecordHandBackWith`, `ReviveEpic`, and `CloseEpicFor`/`finishClose`.
  - Exact `LockEpicLifecycle` (`epic-lifecycle.lock`) mutual exclusion and automatic OS release on process crash.
  - Bounds: 1–2 open ops, 1 close op + unkeyed close, 1–2 hand-back ops, 1–2 Rex sessions, 1–2 distinct hand-back digests, `MaxSeq` up to 2–3, 1–2 Hub links, optional stranger Rex sessions.
- **Static lock-order checker (`TestFlockLockOrderAcyclic`)**:
  - Whole-repository static call graph over all non-test packages in `cmd/` and `internal/`, including `app.Queue` / `app.Terminal` interface resolution, callback closure propagation, loop `defer` self-deadlock detection, and path-sensitive conditional lock/unlock tracking.

### Out of scope

- **TLA+ model**:
  - External deletion of an unrecorded `EpicCreating` session by a raw `rex session kill` (outside adapter commands) when no on-disk session record exists; Rex's `session.create` has no server-side idempotency token, so that external-deletion case is unobservable in principle.
  - Per-pane `PendingRevive` launcher script races inside `launchRevived` (modeled at the `LockEpicLifecycle` mutual-exclusion boundary).
  - Request hash collisions (`sha256`), filesystem corruption/non-atomic `WriteAtomic`, and Hub inbox delivery internals (covered by `verify-hub-inbox`).
  - Unlocked `linkEpic` / `Env.link` racing after `Close` (documented as an adjacent observation in `formal/epic-lifecycle/FINDINGS.md`).
- **Static lock-order checker**:
  - Dynamic reflection or function pointers stored inside map/slice fields at runtime (none exist for locks in this repo).
  - External subprocess locks taken inside the `amq` or `rex` binaries themselves.
  - Per-key partial order within one lock domain (the test enforces the stronger rule that no domain `L` may nest `L → L` at all).

## Telling a Real Bug from a Modeling Error

1. Read the counterexample with `/statechart` to obtain the shortest sequence of steps in the repo's terms.
2. Replay that exact sequence step-by-step against the real Go code (`internal/app` / `internal/store`) in a targeted test or probe.
3. **If the real Go code reproduces the violation**: it is a real product bug. Keep the failing invariant intact, fix the production Go code (or document it in `FINDINGS.md` if read-only), and add a permanent Go regression test.
4. **If the real Go code forbids a step the model allowed**: the model is missing a guard or lock from the Go code. Tighten the model action to match the exact Go `file:line`, never by weakening the invariant.

## Updating the Verification After an Intended Change

- **When production Epic lifecycle code changes**: update the matching actions/invariants in `formal/epic-lifecycle/EpicLifecycle.tla`, verify with `./formal/epic-lifecycle/check.sh` and `/statechart`, prove the check can still fail on a scratch break of the guarded rule, and then update the sync commit SHA above.
- **When a new `fsutil.Flock*` call site is added or removed**: add or remove its canonical function key and lock domain in `knownFlockSites` in `internal/app/lock_order_test.go`, then run `go test -race -v ./internal/app -run TestFlockLockOrderAcyclic`. Never add an allowlist or skip to silence a detected cycle; fix the lock acquisition order in production code.
