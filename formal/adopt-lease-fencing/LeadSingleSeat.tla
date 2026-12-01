-------------------------- MODULE LeadSingleSeat --------------------------
(***************************************************************************)
(* Formal model of read-only Lead single-seat summon fencing in            *)
(* rex-amq-adapter.                                                        *)
(*                                                                         *)
(* Sync commit: f7382c1505acc9a7f3ee5de73959371fe91d3a10                   *)
(* Covered Go files:                                                       *)
(*   - internal/app/summon.go (Summon L95, seatClaim L321, seatTaken L331, *)
(*     leadSeats L356, reserve L444, dropToken L515, resume L543,          *)
(*     start L704)                                                         *)
(*   - internal/app/lead.go (leadRule.holds L28, sessionLead L69,          *)
(*     claimLead L85)                                                      *)
(*   - internal/core/summon.go (GuardSummon L67, SummonCap, MaxDepth)      *)
(*   - internal/store/store.go (PutSummon L671, DeleteSummon L700,         *)
(*     PendingSummons L710, PendingSummonsFor L718)                        *)
(*   - internal/app/adopt.go (commitAdoption atomic PutIdentity +          *)
(*     AcquireLease + DeleteSummon L440-465)                               *)
(***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS
    SummonCap   \* e.g. 3 (small faithful bound for cap checks; prod core.SummonCap = 6)

NONE == "none"

LeadCallers == {"s1", "s2"}
AllHandles  == {"hLead", "hDep", "hNew1", "hNew2"}
RoleName    == "architect"

VARIABLES
    \* Session agents of role "architect": hLead (depth 0, claude, dir d1) is live;
    \* hDep (depth 1, codex, dir d2) starts departed; hNew1/hNew2 are newly launched seats.
    liveSeats,          \* SUBSET AllHandles
    \* Active non-expired summon tokens in store/summons/
    \* Each token: [owner \in {"s1", "s2", "sh"}, forTarget \in {"architect", "hDep"}, seat \in AllHandles]
    pendingTokens,
    \* Two concurrent lead single-seat role summoners (claim != nil):
    \* s1 requests resume_dep or start_other; s2 requests resume_dep or start_own_harness.
    sState,             \* [LeadCallers -> [pc, req, seen, targetSeat, didMail]]
    \* One concurrent handle-based resume summoner (target = "hDep", claim = nil)
    shPC,               \* {"idle", "reserved", "refused", "done"}
    \* Depth-1 seat attempting to summon its own read-only role
    depth1Outcome,      \* {"idle", "refused", "allowed"}
    \* Ghost violation flags
    roleBeatByHandle,   \* TRUE iff role summon reserved while handle-based resume token was pending
    concurrentPairWon,  \* TRUE iff both s1 and s2 won from the same seen snapshot
    refusedMailed,      \* TRUE iff a refused lead single-seat resume mailed hDep
    ownHarnessLaunched  \* TRUE iff start_own_harness ever progressed past refusal

vars == <<liveSeats, pendingTokens, sState, shPC, depth1Outcome,
          roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

-----------------------------------------------------------------------------
(* Helpers mirroring internal/app/summon.go & internal/store/store.go      *)
-----------------------------------------------------------------------------

\* internal/store/store.go:718 PendingSummonsFor(s.id, targets, now)
\* internal/app/summon.go:332-338: targets includes c.role AND every handle of c.role recorded in s.
RoleTargets == {RoleName} \cup AllHandles

PendingForRole ==
    Cardinality({t \in pendingTokens : t.forTarget \in RoleTargets})

\* internal/app/summon.go:331 seatTaken(s, recs, claim)
SeatTaken(seen) ==
    \/ PendingForRole > 0
    \/ \E h \in liveSeats : h \notin seen

TargetSeatFor(w, req) ==
    IF req = "resume_dep" THEN "hDep"
    ELSE IF w = "s1" THEN "hNew1"
    ELSE "hNew2"

AllowedReqs(w) ==
    IF w = "s1" THEN {"resume_dep", "start_other"}
    ELSE {"resume_dep", "start_own_harness"}

InitCaller == [pc |-> "idle", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]

Init ==
    /\ liveSeats          = {"hLead"}
    /\ pendingTokens      = {}
    /\ sState             = [w \in LeadCallers |-> InitCaller]
    /\ shPC               = "idle"
    /\ depth1Outcome      = "idle"
    /\ roleBeatByHandle   = FALSE
    /\ concurrentPairWon  = FALSE
    /\ refusedMailed      = FALSE
    /\ ownHarnessLaunched = FALSE

-----------------------------------------------------------------------------
(* Lead single-seat role summon (summon.go:132-316, 444-512)               *)
-----------------------------------------------------------------------------

\* Step 1 (NO LockLifecycle): plan request, build claim={role, seen}, run pre-check
\* seatTaken (summon.go:244-260) and self-harness check (summon.go:261-265).
\* Because claim != nil, departed hDep is NOT mailed before reserve (summon.go:283).
LeadPlan(w, req) ==
    /\ sState[w].pc = "idle"
    /\ req \in AllowedReqs(w)
    /\ (req = "resume_dep" => "hDep" \notin liveSeats)
    /\ LET seen == liveSeats
       IN
       IF SeatTaken(seen) \/ req = "start_own_harness" THEN
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "refused", req |-> NONE, seen |-> {},
                 targetSeat |-> NONE, didMail |-> FALSE]]
          /\ UNCHANGED <<liveSeats, pendingTokens, shPC, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>
       ELSE
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "planned", req |-> req, seen |-> seen,
                 targetSeat |-> TargetSeatFor(w, req), didMail |-> FALSE]]
          /\ ownHarnessLaunched' = (ownHarnessLaunched \/ req = "start_own_harness")
          /\ UNCHANGED <<liveSeats, pendingTokens, shPC, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed>>

\* Step 2 (UNDER LockLifecycle): reserve (summon.go:444-512).
\* Re-runs GuardSummon, seatTaken (PendingSummonsFor + newly adopted seats), and SummonCap.
LeadReserve(w) ==
    /\ sState[w].pc = "planned"
    /\ LET seen == sState[w].seen
           hasHandlePending == \E t \in pendingTokens : t.forTarget = "hDep"
           overCap == Cardinality(liveSeats) + Cardinality(pendingTokens) + 1 > SummonCap
       IN
       IF SeatTaken(seen) \/ overCap THEN
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "refused", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]]
          /\ refusedMailed' = (refusedMailed \/ sState[w].didMail)
          /\ UNCHANGED <<liveSeats, pendingTokens, shPC, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, ownHarnessLaunched>>
       ELSE
          LET tok == [owner |-> w, forTarget |-> RoleName, seat |-> sState[w].targetSeat]
              other == IF w = "s1" THEN "s2" ELSE "s1"
              sameSnapWin == sState[other].pc \in {"reserved", "launched"} /\ sState[other].seen = seen
          IN
          /\ pendingTokens' = pendingTokens \cup {tok}
          /\ sState' = [sState EXCEPT ![w].pc = "reserved"]
          /\ roleBeatByHandle' = (roleBeatByHandle \/ hasHandlePending)
          /\ concurrentPairWon' = (concurrentPairWon \/ sameSnapWin)
          /\ UNCHANGED <<liveSeats, shPC, depth1Outcome, refusedMailed, ownHarnessLaunched>>

\* Step 3a (post-reserve success): mail departed (if resume_dep) & launch pane (summon.go:307-316).
LeadMailAndLaunch(w) ==
    /\ sState[w].pc = "reserved"
    /\ sState' = [sState EXCEPT ![w] =
          [@ EXCEPT !.pc = "launched",
                    !.req = NONE,
                    !.targetSeat = NONE,
                    !.didMail = (sState[w].req = "resume_dep")]]
    /\ UNCHANGED <<liveSeats, pendingTokens, shPC, depth1Outcome,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

\* Step 3b (post-reserve failure): mail or launch refused/failed -> dropToken (summon.go:309, 546, 706).
LeadDropTokenOnError(w) ==
    /\ sState[w].pc = "reserved"
    /\ pendingTokens' = {t \in pendingTokens : t.owner # w}
    /\ sState' = [sState EXCEPT ![w] =
          [pc |-> "refused", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]]
    /\ UNCHANGED <<liveSeats, shPC, depth1Outcome,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

-----------------------------------------------------------------------------
(* Concurrent handle-based resume (target = "hDep", claim = nil)           *)
-----------------------------------------------------------------------------

\* summon.go:283-315: handle-based resume writes token with For = "hDep" under LockLifecycle.
HandleResumeReserve ==
    /\ shPC = "idle"
    /\ "hDep" \notin liveSeats
    /\ IF Cardinality(liveSeats) + Cardinality(pendingTokens) + 1 > SummonCap THEN
          /\ shPC' = "refused"
          /\ UNCHANGED <<liveSeats, pendingTokens, sState, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>
       ELSE
          LET tok == [owner |-> "sh", forTarget |-> "hDep", seat |-> "hDep"]
          IN
          /\ pendingTokens' = pendingTokens \cup {tok}
          /\ shPC' = "reserved"
          /\ UNCHANGED <<liveSeats, sState, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

-----------------------------------------------------------------------------
(* Atomic Commit Adoption of a launched seat (adopt.go:440-465)            *)
-----------------------------------------------------------------------------

\* Under LockLifecycle: PutIdentity + AcquireLease + DeleteSummon(token) atomically.
AdoptSeat ==
    \E t \in pendingTokens :
        /\ liveSeats' = liveSeats \cup {t.seat}
        /\ pendingTokens' = pendingTokens \ {t}
        /\ shPC' = IF t.owner = "sh" THEN "done" ELSE shPC
        /\ UNCHANGED <<sState, depth1Outcome, roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

-----------------------------------------------------------------------------
(* Depth-1 read-only seat attempting to summon its own role                *)
-----------------------------------------------------------------------------

\* summon.go:356 leadSeats -> sessionLead (Parent != "" => FALSE);
\* core/summon.go:67 GuardSummon(lead=FALSE, depth=1, target="architect") -> cycle refusal.
Depth1SeatAttemptsSummon ==
    /\ depth1Outcome = "idle"
    /\ \E h \in liveSeats : h # "hLead"
    /\ LET isLead == FALSE \* sessionLead(rec) returns false when rec.Parent != "" (lead.go:70)
           depth == 1
           inChain == TRUE
           cycleExempt == isLead /\ depth = 0
       IN depth1Outcome' = IF inChain /\ ~cycleExempt THEN "refused" ELSE "allowed"
    /\ UNCHANGED <<liveSeats, pendingTokens, sState, shPC,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched>>

Done ==
    /\ \A w \in LeadCallers : sState[w].pc \in {"launched", "refused"}
    /\ shPC \in {"idle", "refused", "done"}
    /\ pendingTokens = {}
    /\ UNCHANGED vars

Next ==
    \/ \E w \in LeadCallers : \E req \in AllowedReqs(w) : LeadPlan(w, req)
    \/ \E w \in LeadCallers : LeadReserve(w)
    \/ \E w \in LeadCallers : LeadMailAndLaunch(w)
    \/ \E w \in LeadCallers : LeadDropTokenOnError(w)
    \/ HandleResumeReserve
    \/ AdoptSeat
    \/ Depth1SeatAttemptsSummon
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

AtMostOnePendingRoleSeat ==
    Cardinality({t \in pendingTokens : t.forTarget = RoleName}) <= 1

NoRoleSeatWhileHandleResumePending == ~roleBeatByHandle

AtMostOneWinnerFromConcurrentRace == ~concurrentPairWon

RefusedLeadResumeNeverMails ==
    /\ ~refusedMailed
    /\ \A w \in LeadCallers : (sState[w].pc = "refused") => ~sState[w].didMail

LeadOwnHarnessNeverDuplicated == ~ownHarnessLaunched

DepthOneSeatNeverSummonsOwnRole == depth1Outcome # "allowed"

SummonCapRespected ==
    Cardinality(liveSeats) + Cardinality(pendingTokens) <= SummonCap

=============================================================================
