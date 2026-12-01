# Findings: Adopt, Lease, and Quarantine Fencing

Sync commit verified: `f7382c1505acc9a7f3ee5de73959371fe91d3a10` (`main` / `v0.31.0`).

## Finding 1: `quarantineFenced` re-judges with a stale pre-lock `reader` endpoint after an in-place role, lead, or Hub transition

- **Severity**: High (irreversible silent message loss via wrongful quarantine)
- **Model / Invariant violated**: `formal/adopt-lease-fencing/QuarantineFencing.tla` — `NoWrongfulQuarantine`
- **Status**: Confirmed by TLC (5-step shortest counterexample) and replayed live against current Go code (`internal/app/gateway.go`, `internal/app/adopt.go`, `internal/app/join.go`) at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`. Left unpatched per verification-only boundaries.

### Affected code

- `internal/app/gateway.go:154-202` (`quarantineFenced`):
  - Line 156 computes `reader, err := e.gatewayEndpoint(rec)` from the caller's pre-lock `rec` snapshot.
  - Line 169 reads the fresh record `now, ok, err := e.agentOf(rec.Handle)` under `LockLifecycle`.
  - Line 173 checks `placedAsRead(now, rec)` (`internal/app/gateway.go:207-212` -> `samePlacement` at `internal/app/adopt.go:88-90`). `samePlacement` compares `Handle`, `Epoch`, `Server`, `BlockID`, `Incarnation`, `Session()`, `Place`, and `Fence`, but does **not** check `Role`, `Lead`, or `Hub`.
  - Line 182 calls `again, now, err := e.judge(reader, hdr, links)` using the stale pre-lock `reader` instead of `e.gatewayEndpoint(now)` (shadowing the freshly read `now` variable with the sender endpoint). This contradicts `quarantineFenced`'s own contract at lines 152-153 ("after a readable message is judged again there by the endpoints and links as they are then: one they allow is kept, its reason dropped").
- Callers that pass a pre-lock `rec` snapshot into `e.admit(ctx, rec)`:
  - `internal/app/inject.go:64,116` (`injectLeased` -> `inject` -> `admit`, across Rex RPCs without `LockLifecycle`)
  - `internal/app/managed.go:33,483,540,708,826` (`ManagedMail` -> `readable`/`drain`/etc. -> `admit`, without `LockLifecycle`)
  - `internal/app/adopt.go:594,601` (`admitHeld` holds `LockHandle`, not `LockLifecycle`; `takeRole` in `internal/app/join.go:131` holds `LockLifecycle`, not `LockHandle`)
- Writers that mutate `Role`, `Lead`, or `Hub` under `LockLifecycle` without changing `Epoch`, `Incarnation`, `Place`, `Fence`, or `Sessions`:
  - `internal/app/adopt.go:339-341,400,440-443` (`commitAdoption` taking a role from a launcher label or `AutoPersonal` on the same process/block/session; `internal/store/identity.go:373-374` preserves `Epoch`)
  - `internal/app/join.go:167-180` (`takeRole` changing `Identity.Role`, `SessionCrew`, or `ensureHubPolicy` under `LockLifecycle`)

### Harm

An allowed message is moved permanently out of `inbox/new` into `quarantine/<handle>/` with no drained receipt and no retry:

1. An Epic narrator's `OpControl` directive (`--control`) to an agent that just took `orchestrator` (or `pair` lead) is permanently quarantined as `narrator_never_mails_workers`.
2. Verified mail from a same-Hub personal peer or a linked Epic narrator to an agent that just took `personal` (`AutoPersonal` or `agent join --role personal`) is permanently quarantined as `personal_reaches_only_a_linked_narrator` or `cross_epic`.

### Shortest TLC counterexample (`QuarantineFencing.tla`, 5 steps)

0. **Initial**: Reader is live in `epicA` (`epoch=1`, `fenceGen=0`, `role="none"`), inbox empty.
1. **`GateReadSnapshot`** (`inject.go:64` / `managed.go:33`): Arrival gate caller snapshots `rec` with `snapRole="none"`.
2. **`CommitRoleChange`** (`adopt.go:339-341,440-443` or `join.go:178-179`): Under `LockLifecycle`, reader becomes `role="orchestrator"` while `epoch=1`, `sess="epicA"`, `fenceGen=0` stay unchanged.
3. **`NarratorPostControl`** (`gateway.go:290`): Narrator in `epicA` sends `OpControl` (`Check: true`); `CanExchange` allows it against live `role="orchestrator"`, and the message lands in `inbox`.
4. **`GateJudgeAndPrepare`** (`gateway.go:95-133,156-163`): `admit` sees the message in `inbox`, computes `reader := gatewayEndpoint(staleRec)` (`role="none"`), denies it as `narrator_never_mails_workers`, and writes the prepared quarantine reason `.json`.
5. **`GateCommitQuarantine`** (`gateway.go:164-201`): Under `LockLifecycle`, `quarantineFenced` reads fresh `now` (`role="orchestrator"`), finds `placedAsRead(now, rec) == true`, re-judges with the stale pre-lock `reader` (`role="none"`) at line 182, and calls `MoveToQuarantine`, permanently quarantining an allowed `OpControl` message.

### Live Go reproduction

Replayed step-for-step against `f7382c1505acc9a7f3ee5de73959371fe91d3a10` using only `Env.Adopt` + `Env.post` + `Env.admit` (and independently using `Env.Join` + `Env.post` + `Env.admit`):

- `staleRec`: `role=""`, `epoch=1`, `fence={Server:unix:///fake.sock SessionID:session:epic Generation:0}`
- `fresh` (after repeated `Adopt` with launcher label `"orchestrator | goal"`): `role="orchestrator"`, `epoch=1`, `fence={Server:unix:///fake.sock SessionID:session:epic Generation:0}`
- `placedAsRead(fresh, staleRec)` evaluated to `true`
- `e.admit(ctx, staleRec)` returned `kept=[] err=<nil>`, left `unread=[]`, and permanently quarantined the narrator's `OpControl` message under reason `narrator_never_mails_workers`.

### Suggested fix (reserved for human approval)

In `internal/app/gateway.go:169-196` (`quarantineFenced`), under `LockLifecycle`:

1. Recompute `liveReader, err := e.gatewayEndpoint(now)` from the freshly loaded `now` (rather than reusing the pre-lock `reader`), and abort with `errReaderMoved` if `liveReader != reader` (or pass `liveReader` into `e.judge(liveReader, hdr, links)` and update `q.To = liveReader` when re-writing the quarantine reason).
2. Add a regression test scheduling `Adopt`/`Join` role transitions between `e.agentOf` and `e.admit` / `quarantineFenced`.

Verified in a scratch copy of `QuarantineFencing.tla`: evaluating `AllowedFor(sess, fenceGen, role)` against the live endpoint under `LockLifecycle` passes TLC across all 260 distinct states and all 4 invariants with zero errors.
