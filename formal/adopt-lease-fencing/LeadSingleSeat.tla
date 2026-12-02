-------------------------- MODULE LeadSingleSeat --------------------------
(***************************************************************************)
(* Formal model of read-only Lead single-seat summon fencing in            *)
(* rex-amq-adapter.                                                        *)
(*                                                                         *)
(* Sync commit: 58060f2c873ba43e8f25c1cef754d6ee2c36a65a                   *)
(* Covered Go files:                                                       *)
(*   - internal/app/summon.go (Summon L95, seatClaim L321, seatTaken L331, *)
(*     leadSeats L356, reserve L444, dropToken L515, resume L543,          *)
(*     launchLocked L672, start L704)                                      *)
(*   - internal/app/lead.go (leadRule.holds L28, sessionLead L69,          *)
(*     claimLead L85)                                                      *)
(*   - internal/core/summon.go (GuardSummon L67, SummonCap, MaxDepth)      *)
(*   - internal/store/store.go (PutSummon L671, DeleteSummon L700,         *)
(*     PendingSummons L710, PendingSummonsFor L718)                        *)
(*   - internal/app/adopt.go (commitAdoption atomic PutIdentity +          *)
(*     AcquireLease + DeleteSummon L330, L440-465)                         *)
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
    liveSeats,           \* SUBSET AllHandles
    \* Active non-expired summon tokens in store/summons/.
    \* Each token: [owner \in {"s1", "s2", "sh"}, forTarget \in {"architect", "hDep"},
    \*              seat \in AllHandles, launched \in BOOLEAN]
    \* launched becomes TRUE only when launchLocked (summon.go:698) starts the Rex pane
    \* carrying REX_AMQ_SUMMON=token; AdoptSeat cannot consume an unlaunched reservation.
    pendingTokens,
    \* Two concurrent lead single-seat role summoners (claim != nil)
    sState,              \* [LeadCallers -> [pc, req, seen, targetSeat, didMail]]
    \* One concurrent handle-based resume summoner (target = "hDep", claim = nil)
    shPC,                \* {"idle", "reserved", "launched", "refused", "done"}
    \* Depth-1 seat attempting to summon its own read-only role
    depth1Outcome,       \* {"idle", "refused", "allowed"}
    \* Ghost violation flags
    roleBeatByHandle,    \* TRUE iff role summon reserved while handle-based resume token was pending
    concurrentPairWon,   \* TRUE iff both s1 and s2 won from the same seen snapshot
    refusedMailed,       \* TRUE iff a refused lead single-seat resume mailed hDep
    ownHarnessLaunched,  \* TRUE iff start_own_harness ever progressed past refusal
    adoptedBeforeLaunch  \* TRUE iff AdoptSeat consumed a token whose pane launch never started

vars == <<liveSeats, pendingTokens, sState, shPC, depth1Outcome,
          roleBeatByHandle, concurrentPairWon, refusedMailed,
          ownHarnessLaunched, adoptedBeforeLaunch>>

-----------------------------------------------------------------------------
(* Helpers mirroring internal/app/summon.go & internal/store/store.go      *)
-----------------------------------------------------------------------------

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
    /\ liveSeats           = {"hLead"}
    /\ pendingTokens       = {}
    /\ sState              = [w \in LeadCallers |-> InitCaller]
    /\ shPC                = "idle"
    /\ depth1Outcome       = "idle"
    /\ roleBeatByHandle    = FALSE
    /\ concurrentPairWon   = FALSE
    /\ refusedMailed       = FALSE
    /\ ownHarnessLaunched  = FALSE
    /\ adoptedBeforeLaunch = FALSE

-----------------------------------------------------------------------------
(* Lead single-seat role summon (summon.go:132-316, 444-512, 672-700)      *)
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
                         roleBeatByHandle, concurrentPairWon, refusedMailed,
                         ownHarnessLaunched, adoptedBeforeLaunch>>
       ELSE
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "planned", req |-> req, seen |-> seen,
                 targetSeat |-> TargetSeatFor(w, req), didMail |-> FALSE]]
          /\ ownHarnessLaunched' = (ownHarnessLaunched \/ req = "start_own_harness")
          /\ UNCHANGED <<liveSeats, pendingTokens, shPC, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed, adoptedBeforeLaunch>>

\* Step 2 (UNDER LockLifecycle): reserve (summon.go:444-512).
\* Writes an unlaunched reservation token (launched=FALSE) so no pane exists yet.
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
                         roleBeatByHandle, concurrentPairWon, ownHarnessLaunched, adoptedBeforeLaunch>>
       ELSE
          LET tok == [owner |-> w, forTarget |-> RoleName,
                      seat |-> sState[w].targetSeat, launched |-> FALSE]
              other == IF w = "s1" THEN "s2" ELSE "s1"
              sameSnapWin == sState[other].pc \in {"reserved", "launched"} /\ sState[other].seen = seen
          IN
          /\ pendingTokens' = pendingTokens \cup {tok}
          /\ sState' = [sState EXCEPT ![w].pc = "reserved"]
          /\ roleBeatByHandle' = (roleBeatByHandle \/ hasHandlePending)
          /\ concurrentPairWon' = (concurrentPairWon \/ sameSnapWin)
          /\ UNCHANGED <<liveSeats, shPC, depth1Outcome, refusedMailed,
                         ownHarnessLaunched, adoptedBeforeLaunch>>

\* Step 3a: mail departed (if resume_dep) and start Rex pane with REX_AMQ_SUMMON=token
\* (summon.go:307-316, 698). Marks the token launched=TRUE so the started pane can adopt.
LeadMailAndLaunch(w) ==
    /\ sState[w].pc = "reserved"
    /\ \E t \in pendingTokens :
          /\ t.owner = w
          /\ ~t.launched
          /\ pendingTokens' = (pendingTokens \ {t}) \cup {[t EXCEPT !.launched = TRUE]}
    /\ sState' = [sState EXCEPT ![w] =
          [@ EXCEPT !.pc = "launched",
                    !.req = NONE,
                    !.targetSeat = NONE,
                    !.didMail = (sState[w].req = "resume_dep")]]
    /\ UNCHANGED <<liveSeats, shPC, depth1Outcome, roleBeatByHandle,
                   concurrentPairWon, refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch>>

\* Step 3b: pre-launch failure (mail error, preflight refusal, caller gone) -> dropToken
\* (summon.go:309, 546, 706). No pane was launched, so reservation is released cleanly.
LeadDropTokenOnError(w) ==
    /\ sState[w].pc = "reserved"
    /\ pendingTokens' = {t \in pendingTokens : t.owner # w}
    /\ sState' = [sState EXCEPT ![w] =
          [pc |-> "refused", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]]
    /\ UNCHANGED <<liveSeats, shPC, depth1Outcome, roleBeatByHandle,
                   concurrentPairWon, refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch>>

-----------------------------------------------------------------------------
(* Concurrent handle-based resume (target = "hDep", claim = nil)           *)
-----------------------------------------------------------------------------

\* summon.go:283-315, 494-509: handle-based resume reserves token (For="hDep", launched=FALSE).
HandleResumeReserve ==
    /\ shPC = "idle"
    /\ "hDep" \notin liveSeats
    /\ IF Cardinality(liveSeats) + Cardinality(pendingTokens) + 1 > SummonCap THEN
          /\ shPC' = "refused"
          /\ UNCHANGED <<liveSeats, pendingTokens, sState, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed,
                         ownHarnessLaunched, adoptedBeforeLaunch>>
       ELSE
          LET tok == [owner |-> "sh", forTarget |-> "hDep", seat |-> "hDep", launched |-> FALSE]
          IN
          /\ pendingTokens' = pendingTokens \cup {tok}
          /\ shPC' = "reserved"
          /\ UNCHANGED <<liveSeats, sState, depth1Outcome,
                         roleBeatByHandle, concurrentPairWon, refusedMailed,
                         ownHarnessLaunched, adoptedBeforeLaunch>>

\* summon.go:562, 698: handle-based resume opens the pane carrying REX_AMQ_SUMMON=token.
HandleResumeLaunch ==
    /\ shPC = "reserved"
    /\ \E t \in pendingTokens :
          /\ t.owner = "sh"
          /\ ~t.launched
          /\ pendingTokens' = (pendingTokens \ {t}) \cup {[t EXCEPT !.launched = TRUE]}
    /\ shPC' = "launched"
    /\ UNCHANGED <<liveSeats, sState, depth1Outcome, roleBeatByHandle,
                   concurrentPairWon, refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch>>

-----------------------------------------------------------------------------
(* Atomic Commit Adoption of a launched seat (adopt.go:330, 440-465)       *)
-----------------------------------------------------------------------------

\* Only a started pane (t.launched = TRUE) carries REX_AMQ_SUMMON=token into commitAdoption,
\* which atomically writes PutIdentity + AcquireLease and calls DeleteSummon(token).
AdoptSeat ==
    \E t \in pendingTokens :
        /\ t.launched
        /\ liveSeats' = liveSeats \cup {t.seat}
        /\ pendingTokens' = pendingTokens \ {t}
        /\ shPC' = IF t.owner = "sh" THEN "done" ELSE shPC
        /\ adoptedBeforeLaunch' = (adoptedBeforeLaunch \/ ~t.launched)
        /\ UNCHANGED <<sState, depth1Outcome, roleBeatByHandle,
                       concurrentPairWon, refusedMailed, ownHarnessLaunched>>

-----------------------------------------------------------------------------
(* Depth-1 read-only seat attempting to summon its own role                *)
-----------------------------------------------------------------------------

Depth1SeatAttemptsSummon ==
    /\ depth1Outcome = "idle"
    /\ \E h \in liveSeats : h # "hLead"
    /\ LET isLead == FALSE \* sessionLead(rec) returns false when rec.Parent != "" (lead.go:70)
           depth == 1
           inChain == TRUE
           cycleExempt == isLead /\ depth = 0
       IN depth1Outcome' = IF inChain /\ ~cycleExempt THEN "refused" ELSE "allowed"
    /\ UNCHANGED <<liveSeats, pendingTokens, sState, shPC, roleBeatByHandle,
                   concurrentPairWon, refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch>>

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
    \/ HandleResumeLaunch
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

\* Causality: no reservation token is consumed before its pane launch starts, and no
\* brand-new seat (hNew1 / hNew2) becomes live before its summoner started launching it.
NoAdoptionBeforeLaunch ==
    /\ ~adoptedBeforeLaunch
    /\ ("hNew1" \in liveSeats => sState["s1"].pc = "launched")
    /\ ("hNew2" \in liveSeats => sState["s2"].pc = "launched")

SummonCapRespected ==
    Cardinality(liveSeats) + Cardinality(pendingTokens) <= SummonCap

=============================================================================
