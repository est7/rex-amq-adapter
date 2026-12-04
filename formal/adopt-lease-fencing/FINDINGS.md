# Findings: Adopt, Lease, and Quarantine Fencing

Note: the narrator and its `OpControl` were retired after this finding. The
model now names the same fence through the Operator's `OpOperatorRelay` to the
Epic's lead (`OperatorRelay`, role `"lead"`); the race and its fix below are
unchanged.

Sync commit verified: `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea` (`fix/s4-epic-lifecycle-and-link`, unchanged on quarantine/adopt/summon surface since `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`).

## Finding 1: `quarantineFenced` re-judges with a stale pre-lock `reader` endpoint after an in-place role, lead, or Hub transition

- **Severity**: High (irreversible silent message loss via wrongful quarantine)
- **Model / Invariant violated**: `formal/adopt-lease-fencing/QuarantineFencing.tla` — `NoWrongfulQuarantine`
- **Status**: **Resolved** as of `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`. Originally discovered by TLC (5-step shortest counterexample) and confirmed via live Go replay at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.

### Affected code (at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`)

- `internal/app/gateway.go:154-202` (`quarantineFenced`):
  - Line 156 computed `reader, err := e.gatewayEndpoint(rec)` from the caller's pre-lock `rec` snapshot.
  - Line 169 read the fresh record `now, ok, err := e.agentOf(rec.Handle)` under `LockLifecycle`.
  - Line 173 checked `placedAsRead(now, rec)` (`internal/app/gateway.go:207-212` -> `samePlacement` at `internal/app/adopt.go:88-90`). `samePlacement` compares `Handle`, `Epoch`, `Server`, `BlockID`, `Incarnation`, `Session()`, `Place`, and `Fence`, but intentionally does **not** check `Role`, `Lead`, or `Hub` (3-phase `Adopt` uses `samePlacement` for lease/block/fence continuity).
  - Line 182 called `again, now, err := e.judge(reader, hdr, links)` using the stale pre-lock `reader` instead of `e.gatewayEndpoint(now)` (shadowing the freshly read `now` variable with the sender endpoint). This contradicted `quarantineFenced`'s own contract at lines 152-153 ("after a readable message is judged again there by the endpoints and links as they are then: one they allow is kept, its reason dropped").
- Callers that pass a pre-lock `rec` snapshot into `e.admit(ctx, rec)`:
  - `internal/app/inject.go:64,116` (`injectLeased` -> `inject` -> `admit`, across Rex RPCs without `LockLifecycle`)
  - `internal/app/managed.go:33,483,540,708,826` (`ManagedMail` -> `readable`/`drain`/etc. -> `admit`, without `LockLifecycle`)
  - `internal/app/adopt.go:594,601` (`admitHeld` holds `LockHandle`, not `LockLifecycle`; `takeRole` in `internal/app/join.go:131` holds `LockLifecycle`, not `LockHandle`)
- Writers that mutate `Role`, `Lead`, or `Hub` under `LockLifecycle` without changing `Epoch`, `Incarnation`, `Place`, `Fence`, or `Sessions`:
  - `internal/app/adopt.go:339-341,400,440-443` (`commitAdoption` taking a role from a launcher label or `AutoPersonal` on the same process/block/session; `internal/store/identity.go:373-374` preserves `Epoch`)
  - `internal/app/join.go:167-180` (`takeRole` changing `Identity.Role`, `SessionCrew`, or `ensureHubPolicy` under `LockLifecycle`)

### Harm (prior to fix)

An allowed message was moved permanently out of `inbox/new` into `quarantine/<handle>/` with no drained receipt and no retry:

1. An Epic narrator's `OpControl` directive (`--control`) to an agent that just took `orchestrator` (or `pair` lead) was permanently quarantined as `narrator_never_mails_workers`.
2. Verified mail from a same-Hub personal peer or a linked Epic narrator to an agent that just took `personal` (`AutoPersonal` or `agent join --role personal`) was permanently quarantined as `personal_reaches_only_a_linked_narrator` or `cross_epic`.

### Original shortest TLC counterexample (`QuarantineFencing.tla` at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`, 5 steps)

0. **Initial**: Reader is live in `epicA` (`epoch=1`, `fenceGen=0`, `role="none"`), inbox empty.
1. **`GateReadSnapshot`** (`inject.go:64` / `managed.go:33`): Arrival gate caller snapshots `rec` with `snapRole="none"`.
2. **`CommitRoleChange`** (`adopt.go:339-341,440-443` or `join.go:178-179`): Under `LockLifecycle`, reader becomes `role="orchestrator"` while `epoch=1`, `sess="epicA"`, `fenceGen=0` stay unchanged.
3. **`NarratorPostControl`** (`gateway.go:299`): Narrator in `epicA` sends `OpControl` (`Check: true`); `CanExchange` allows it against live `role="orchestrator"`, and the message lands in `inbox`.
4. **`GateJudgeAndPrepare`** (`gateway.go:95-133,156-163`): `admit` sees the message in `inbox`, computes `reader := gatewayEndpoint(staleRec)` (`role="none"`), denies it as `narrator_never_mails_workers`, and writes the prepared quarantine reason `.json`.
5. **`GateCommitQuarantine`** (`gateway.go:164-201` prior to fix): Under `LockLifecycle`, `quarantineFenced` read fresh `now` (`role="orchestrator"`), found `placedAsRead(now, rec) == true`, re-judged with the stale pre-lock `reader` (`role="none"`), and called `MoveToQuarantine`, permanently quarantining an allowed `OpControl` message.

### Resolution (`76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`)

- **Product fix (`internal/app/gateway.go:177-205`)**: Under `LockLifecycle`, after confirming `placedAsRead(now, rec)`, `quarantineFenced` now recomputes `liveReader, err := e.gatewayEndpoint(now)` (capturing live `Role`, `Lead`, and `Hub` without introducing any new locks) and re-judges readable mail with `e.judge(liveReader, hdr, links)`. If `again.Allow`, it drops the prepared `.json` reason file and keeps the message in the inbox. If the message remains denied (readable or `ReasonUnreadableHeader`) and any of `q.To`, `q.Decision`, or `q.From` changed, it rewrites the prepared quarantine reason with the live values before calling `MoveToQuarantine`. `samePlacement` (`internal/app/adopt.go:88`) remains focused on lease/block/fence placement so 3-phase `Adopt` and `AdoptLease.tla` stay unchanged.
- **Go regression tests (`internal/app/quarantine_fencing_test.go`)**: Added 6 race-enabled regression tests (7 cases) covering `Adopt` role transition, `Join` orchestrator role transition, `Join` personal/Hub transition, `Join` pair-crew `Lead` transition (role unchanged), still-denied readable and unreadable-header reason updates (`q.To` and `q.Decision`), and a concurrent `Adopt` race firing inside `quarantineFenced` before `LockLifecycle`. All failed RED before `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec` and pass GREEN with `go test -race`.
- **Formal model verification**: Updated `QuarantineFencing.tla` (`GateCommitQuarantine`) to re-evaluate `AllowedFor(sess, fenceGen, role)` under `LockLifecycle` matching `internal/app/gateway.go:177-205`. `./formal/adopt-lease-fencing/check.sh` now passes all three TLC models with zero errors (`AdoptLease`: 321,730 distinct states; `QuarantineFencing`: 260 distinct states across all 4 invariants; `LeadSingleSeat`: 302 distinct states), and `TestCanExchangeExhaustive` passes all 16,727,040 evaluations.
