# Formal Verification Findings — Epic Lifecycle (`main@f7382c1505acc9a7f3ee5de73959371fe91d3a10`)

TLC model checking of `formal/epic-lifecycle/EpicLifecycle.tla` (`EpicLifecycle.cfg`, 238,810 reachable states on the clean invariants) uncovered **two genuine product bugs** in the Epic lifecycle implementation at commit `f7382c1505acc9a7f3ee5de73959371fe91d3a10`. Both counterexamples were replayed step-by-step against the real Go code in `internal/app` and reproduced verbatim.

Per verification-only scope (`Findings stay findings`), neither property was weakened and no production `.go` file was patched.

---

## Finding 1: `AtMostOneSessionPerOpenOp` violated — a single `epic open --op-id` can create two Rex sessions

- **Violated invariant**: `AtMostOneSessionPerOpenOp` (at most one Rex session created per open `--op-id`, even across crashes and retries).
- **Harm**: An idempotent retry of `epic open --op-id <id>` creates a second live Rex session (with `Replayed: false`) after an operator already closed the first session that the same `--op-id` created, breaking the idempotency promise in `internal/app/epic.go:276-281` and silently restarting a cancelled Epic.
- **Root cause (`file:line`)**:
  1. `internal/app/epic.go:456, 531-561` (`newEpicSession`): creates the Rex session (`Rex.NewSession`, line 537) and writes `sessions/<id>/policy.json` (`PutSessionPolicy` with `Kind: PolicyEpic`, line 556) **before** `OpenEpicFor` records `SessionID` on the open op record (`advanceEpic`, `internal/app/epic.go:491`).
  2. `internal/app/close.go:319-320` (`closeTarget`): authorizes any non-personal operator to close a session solely on `hasPolicy && p.Epic()`, even when no `lifecycle.json` exists and an `EpicCreating` open op has not yet recorded that session.
  3. `internal/app/epic_lifecycle.go:307-346` (`adoptCreated`): only inspects live sessions returned by `e.Rex.ListSessions(ctx)`. When `len(fresh) == 0`, it returns `found = false, err = nil` (line 346), causing `OpenEpicFor` (`internal/app/epic.go:404-456`) to fall through and create a brand-new Rex session. Neither `closeEpic` nor `adoptCreated` checks `EpicOp(EpicOpOpen)` / on-disk closed lifecycles or policies created after `PriorSessions`.

### Shortest TLC Counterexample (9 steps)

1. `OpenStartNew("o1")`: writes `epic-ops/open-<hash(o1)>.json` in `creating` with `PriorSessions = {}`.
2. `OpenRexCreate`: Rex creates `s1`.
3. `OpenWritePolicy`: `newEpicSession` writes `sessions/s1/policy.json` (`PolicyEpic`).
4. `OpenCrashBeforeOpRecord`: process crashes (or `PutEpicOp` fails, as in `breakOpRecord`) before writing `SessionID: s1` into the open op record; `LockEpicLifecycle` is released.
5. `CloseStartWithOp("c1", "s1")` (or `CloseStartNoOp("s1")`): operator closes `s1`, authorized via `hasPolicy && p.Epic()`.
6. `CloseKillAndPark`: `finishClose` kills `s1` in Rex (`rexSessions = {}`).
7. `CloseCrashMidOp` (or completing `CloseWriteTombstone`): `LockEpicLifecycle` is released; `s1` is no longer in `Rex.ListSessions()`.
8. `OpenStartNew("o1")`: retry of `--op-id o1` runs `adoptCreated`, finds `fresh = {}`, returns `found = false`, and falls through to create.
9. `OpenRexCreate`: Rex creates a **second** session `s2` for the same `--op-id o1` (`createdByOp["o1"] = {"s1", "s2"}`).

### Real Go Reproduction

Replayed against `internal/app` at `f7382c1505acc9a7f3ee5de73959371fe91d3a10` using `openEpicWorld` + `breakOpRecord` + `e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-1", Asked: "cancel it"})` + retry `e.OpenEpic` with the same `OpID: "op-dup-1"`:

```text
operator closed session:epic-1: state=closed killed=[session:epic-1]
REPRODUCED FINDING 1: single OpID "op-dup-1" created 2 Rex sessions (first=session:epic-1, retry=session:epic-2, replayed=false)
```

### Possible Fix Directions (Reserved for est9)

- Record `OpenOpID` in `SessionPolicy` (or reconcile any `EpicCreating` open op before `closeEpic` kills a `hasPolicy`-only session, refusing/binding `s1` to `o1` before closing), AND/OR have `adoptCreated` also inspect on-disk `EpicLifecycles()` / session policies not in `PriorSessions` so an already-closed session created for `op` is never silently replaced by a second session.

---

## Finding 2: `ClosedLinksPreserved` violated — `finishClose` permanently drops effective `ClosedLinks` when `lifecycle.json` is absent

- **Violated invariant**: `ClosedLinksPreserved` (every Hub/personal link effective when `finishClose` enters its unlink phase is preserved durably on the closed `lifecycle.json` tombstone).
- **Harm**: `lifecycle.json` is written with `State: "closed"` and `ClosedLinks: []` even though a link was effective when close began unlinking. Because `epic list --include-closed` authorizes archived views strictly from `ClosedLinks` (`internal/store/epic_lifecycle.go:103-107`), the Hub permanently loses archived access to the closed Epic.
- **Root cause (`file:line`)**:
  1. `internal/app/epic_lifecycle.go:443, 459-475` (`finishClose`): when `hasLC == false` (no `lifecycle.json` exists yet — reachable either for a pre-lifecycle Epic, or when `OpenEpicFor` wrote `PutEpicOp(PartialStart)` at `epic_lifecycle.go:198` and crashed before `PutEpicLifecycle(PartialStart)` at line 202, followed by `reconcileOpen` linking the session at line 261 before `lockedAdvanceEpic` at line 269), line 465 (`if hasLC && !slices.Equal(closedLinks, lcExisting.ClosedLinks)`) skips persisting `ClosedLinks` to `lifecycle.json` and proceeds directly to `Store.DeleteLink(l)` at line 472.
  2. If close #1 (`--op-id c1`) crashes after `DeleteLink` and before `advanceEpic(EpicClosed)` (line 481), the only surviving copy of the unlinked grant is inside `epic-ops/close-<hash(c1)>.json` (`op.ClosedLinks`).
  3. A second close without `--op-id` (or with a different `--op-id c2`) enters via `closeTarget`'s `hasPolicy && p.Epic()` branch (`internal/app/close.go:319`), sees `links = []` and `hasLC == false`, and writes `lifecycle.json` with `State: "closed", ClosedLinks: []`.
  4. When close #1 later replays (`internal/app/close.go:495-504`, `replayClose`), it sees `lc.State == store.EpicClosed` and marks `c1` closed **without merging `op.ClosedLinks` back into `lc.ClosedLinks`**.
  5. *(Simpler single-caller variant)*: When an unkeyed close (`op == nil`) closes a `hasLC == false` Epic and crashes between `DeleteLink` (line 472) and `advanceEpic` (line 481), **neither** `op.ClosedLinks` nor `lc.ClosedLinks` was written before `DeleteLink`, so retrying immediately loses all effective links.

### Shortest TLC Counterexample (15 steps)

1. `OpenStartNew("o1")` -> `OpenRexCreate` (`s1`) -> `OpenWritePolicy` (`s1`).
2. `OpenRecordOpPartial`: writes `EpicOp(o1)` as `partial_start` with `SessionID = s1`.
3. `OpenCrashAfterOpWrite`: crashes before `PutEpicLifecycle(partial_start)` (`lifecycle.json` absent).
4. `OpenLinkSession("o1", "l1")`: `reconcileOpen` links `l1` to `s1` (`activeLinks[s1] = {"l1"}`).
5. `CloseStartWithOp("c1", "s1")` -> `CloseKillAndPark` -> `ClosePersistClosedLinks`: persists `l1` into `closeOpLinks["c1"]` only (skips `lifecycle.json` because `lcExists["s1"] = FALSE`).
6. `CloseDeleteOneLink("l1")`: deletes `l1` from `activeLinks[s1]`.
7. `CloseCrashMidOp`: crashes before `CloseWriteTombstone`.
8. `CloseStartNoOp("s1")` -> `CloseKillAndPark` -> `ClosePersistClosedLinks` -> `CloseWriteTombstone`: writes `lcState["s1"] = "closed"` with `lcClosedLinks["s1"] = {}` while `unlinkEffective["s1"] = {"l1"}`.

### Real Go Reproduction

Replayed against `internal/app` at `f7382c1505acc9a7f3ee5de73959371fe91d3a10` using `closeWorld` + `PutSessionPolicy(PolicyEpic)` (no `lifecycle.json`), injecting an obstacle at `advanceEpic(EpicClosed)` immediately after `DeleteLink` emptied `links.json`, running `e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic", Asked: "finish close"})`, and replaying `e.CloseEpic` with `OpID: "c1"`:

```text
REPRODUCED FINDING 2: closed tombstone has state=closed ClosedLinks=[] (lost effective link [{Hub: Personal:{Server:unix:///fake.sock SessionID:session:me} ... Epic:{Server:unix:///fake.sock SessionID:session:epic}}] still saved in op c1=[...])
```

### Possible Fix Directions (Reserved for est9)

- In `finishClose` (`internal/app/epic_lifecycle.go:465`), if `!hasLC && len(closedLinks) > 0`, materialize a minimal `partial_start` (or `lcExisting` seeded with `SessionID` / `Server` / `ClosedLinks`) `lifecycle.json` **before** the first `DeleteLink` so `ClosedLinks` never depends on `op != nil` or on `hasLC` already being true.
- Additionally, in `replayClose` (`internal/app/close.go:497-504`), merge any `op.ClosedLinks` not yet in `lc.ClosedLinks` back into `lifecycle.json` before advancing `op` to `EpicClosed`.

---

## Verified Clean Properties (No Violation Found)

Every bound below has a checked-in TLC configuration under `formal/epic-lifecycle/` and a matching archived complete TLC run (0 states left on queue, exit 0) in the Slice 4 run directory:

| Checked-in Config | Exact Command | Invariants Checked | Distinct States | States Generated | Depth | Result |
| --- | --- | --- | ---: | ---: | ---: | --- |
| `EpicLifecycleCleanInvariants.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleCleanInvariants.cfg` | 4 clean invariants + `NoDeadlock` (default bound: `MaxSeq=2`, 2 digests, 2 sessions, 1 link, unkeyed close) | 238,810 | 699,544 | 36 | Pass (1s) |
| `EpicLifecycleMultiOpenCleanInvariants.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleMultiOpenCleanInvariants.cfg` | 4 clean invariants + `NoDeadlock` (2 competing open ops `o1`/`o2`, stranger sessions `AllowStranger=TRUE`, unkeyed close) | 2,929,051 | 8,106,910 | 41 | Pass (8s) |
| `EpicLifecycleHandBackSeq3.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg` | All 6 invariants + `NoDeadlock` (`MaxSeq=3`, 2 hand-back op-ids `h1`/`h2`, 2 digests, 1 session, 1 link, keyed close) | 104,582 | 333,813 | 24 | Pass (1s) |
| `EpicLifecycleChart.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleChart.cfg` | All 6 invariants + `NoDeadlock` (compact single-session chart model) | 428 | 1,086 | 15 | Pass (<1s) |

(`EpicLifecycle.cfg` and `EpicLifecycleMultiOpen.cfg` include all 6 invariants on the full bounds and intentionally stop with exit 12 on the two open findings above; `EpicLifecycleCleanInvariants.cfg` and `EpicLifecycleMultiOpenCleanInvariants.cfg` omit `AtMostOneSessionPerOpenOp` and `ClosedLinksPreserved` solely to verify the remaining 4 invariants and deadlock exhaustively until the two product bugs above are fixed.)

Across all checked-in bounds above, TLC verified that all of the following hold without violation:

1. **`MonotonicAndClosedIrreversible`**: `lcState` rank never decreases (`partial_start(1) < opened(2) < hand_back(3) < closed(4)`), including when a first hand-back seeds `lifecycle.json` from absence ahead of `adoptCreated` or `advanceEpic`, and once `closed` it stays `closed` forever.
2. **`CloseOpImpliesClosedTombstone`**: `advanceEpic(EpicClosed)` persists `lifecycle.json` before marking the close op `closed`, so `replayClose` never returns early ahead of a durable tombstone.
3. **`HandBackSafety`**: `NoteHandBack` never panics on a `Seq -> Digest` conflict, every `Seq` keeps its digest forever, every hand-back `--op-id` binds to a single `Seq`, and `recordHandBack` never overwrites an unbackfilled `hand-back.json` — including first hand-back on an eligible live-lead / legacy Epic with no `lifecycle.json`.
4. **`CloseReviveMutualExclusion`**: `LockEpicLifecycle` + `Rex.InspectSession` keep Close and Revive mutually exclusive and prevent Revive from launching agents into a closed or killed session.
5. **Static Flock Lock-Order DAG (`TestFlockLockOrderAcyclic`)**: All 20 production `fsutil.Flock` / `FlockShared` / `FlockDir` call sites across 19 lock domains and 31 extracted interprocedural lock-order edges form a strict DAG with zero cycles, zero escaped `fsutil.Flock*` function-value references, zero unresolved indirect `func()`-returning lock calls, and zero untransferred/leaked live locks.

## Adjacent Observation (Outside the 4 Primary Properties)

- `internal/app/epic.go:233-243` (`linkEpic`) and `internal/app/gateway.go:541-547` (`Env.link`) call `Store.PutLink` without holding `LockEpicLifecycle` (and for non-personal openers at `epic.go:242`, without checking `Rex.InspectSession` or `EpicLifecycle`). If `CloseEpicFor` closes a session in the window between `OpenEpicFor`'s `release()` (`epic.go:492`) and `e.linkEpic` (`epic.go:507`), a late `PutLink` can attach a live link to an already-closed Epic.
