------------------------- MODULE PersonalFailover -------------------------
(*
 * TLA+ specification of Hub narrator-to-personal routing, pre-append vs
 * post-append gateway checks, and personal-agent departure / adoption failover
 * in rex-amq-adapter.
 *
 * Sync commit: f7382c1505acc9a7f3ee5de73959371fe91d3a10
 *
 * Covered source files and functions:
 *   - internal/app/route.go:
 *       routeNarratorMail, livePersonal, mostRecentPersonal,
 *       redeliverFrom, redeliverOne (LockRedelivery, ReadHeader,
 *       mostRecentPersonal, Env.post, PutRedelivery), redeliverPending
 *   - internal/app/managed.go:
 *       managed.post (routeNarratorMail :187, admits :207, keepNarratorMail :242,
 *       Env.post :288, repairWakers :317/:462-478, noteNarratorDelivery :351)
 *   - internal/app/gateway.go:
 *       gatewayEndpoint (:46-59), admits (:277-288), Env.post / checkedRecipients (:259-357)
 *   - internal/core/hub.go:
 *       LinkMatchesPersonal (:43-45)
 *   - internal/app/lifecycle.go:
 *       Depart, park, finishDeparture (:262-300), collectOne (:397-411)
 *   - internal/app/adopt.go:
 *       Adopt (finishAdoption :509, redeliverPending :516-519)
 *   - internal/store/hubinbox.go:
 *       AppendHubInbox
 *
 * Scope & bounds:
 *   - Models one Hub-linked narrator sending one message via `--to personal`
 *     with two Hub personal agents P = {"p1", "p2"} ("p1" is PreferredPersonal
 *     and the link's opening session l.Personal; "p2" is a Hub peer).
 *   - Models separate indivisible steps for pre-append admits(o), AppendHubInbox,
 *     Env.post checkedRecipients, AMQ inbox write, repairWakers, and for
 *     finishDeparture / redeliverPending (scan+select, AMQ redelivery write,
 *     PutRedelivery, Store.FinishDeparture) with LockRedelivery mutual exclusion.
 *   - Bounds re-adoption to at most one AdoptPersonal step (adoptCount <= 1),
 *     permitted even while the peer personal agent is live.
 *   - Excludes 7-day ReserveFor identity expiry (forgetIfOver).
 *)
EXTENDS Naturals

P == {"p1", "p2"}
Other(p) == IF p = "p1" THEN "p2" ELSE "p1"

VARIABLES
    pState,        \* [P -> {"live", "departing", "departed"}]
    depPc,         \* [P -> {"none", "scan", "redel_posting", "redel_record", "finishing"}]
    adoptSweep,    \* [P -> {"none", "scan", "redel_posting", "redel_record"}]
    inbox,         \* [P -> {"empty", "unread", "read"}]
    redelivered,   \* [P -> BOOLEAN]: Store.Redelivered for the copy in p's inbox
    hubInboxKept,  \* BOOLEAN: entry durably appended to Hub inbox.jsonl
    sendPc,        \* "init" | "routed" | "admitted" | "kept" | "posting" | "post_done" | "done" | "refused"
    target,        \* "none" | "hub" | P
    adoptCount     \* 0..1: bound on AdoptPersonal transitions

vars == <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

\* LockRedelivery(id) for the message in q's mailbox (internal/app/route.go:390).
RedelLockFree(q) ==
    /\ depPc[q] \notin {"redel_posting", "redel_record"}
    /\ adoptSweep[Other(q)] \notin {"redel_posting", "redel_record"}

Init ==
    /\ pState \in {
           [p \in P |-> "live"],
           [p \in P |-> IF p = "p1" THEN "live" ELSE "departed"],
           [p \in P |-> IF p = "p2" THEN "live" ELSE "departed"],
           [p \in P |-> "departed"]
       }
    /\ depPc = [p \in P |-> "none"]
    /\ adoptSweep = [p \in P |-> "none"]
    /\ inbox = [p \in P |-> "empty"]
    /\ redelivered = [p \in P |-> FALSE]
    /\ hubInboxKept = FALSE
    /\ sendPc = "init"
    /\ target = "none"
    /\ adoptCount = 0

(* 1. routeNarratorMail -> livePersonal (internal/app/route.go:148-167, 213-272):
 * chooses preferred personal "p1" if live, else live peer "p2", else "hub". *)
RouteNarratorMail ==
    /\ sendPc = "init"
    /\ target' = IF pState["p1"] = "live" THEN "p1"
                 ELSE IF pState["p2"] = "live" THEN "p2"
                 ELSE "hub"
    /\ sendPc' = "routed"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, adoptCount>>

(* 2a. Pre-append gateway check admits(o) passes (internal/app/managed.go:207,
 * gateway.go:46-55, 277-288, core/hub.go:43-45):
 * - target = "hub" has empty o.To -> passes.
 * - target = "p1" (session l.Personal) matches LinkMatchesPersonal even after !Live().
 * - target = "p2" requires p2 live so gatewayEndpoint populates ep.Hub. *)
AdmitsPass ==
    /\ sendPc = "routed"
    /\ (target \in {"hub", "p1"} \/ pState["p2"] = "live")
    /\ sendPc' = "admitted"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 2b. Pre-append gateway check admits(o) refuses when non-preferred Hub peer p2
 * departed between routeNarratorMail and admits (internal/app/managed.go:207-209):
 * returns ErrRefused before AppendHubInbox; nothing is kept or delivered. *)
AdmitsRefuse ==
    /\ sendPc = "routed"
    /\ target = "p2"
    /\ pState["p2"] /= "live"
    /\ sendPc' = "refused"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 3. keepNarratorMail -> AppendHubInbox (internal/app/managed.go:242,
 * internal/store/hubinbox.go:125-195): durably writes entry before any AMQ
 * delivery. When target = "hub", settles Hub-only with no AMQ post. *)
KeepInHubInbox ==
    /\ sendPc = "admitted"
    /\ hubInboxKept' = TRUE
    /\ sendPc' = IF target = "hub" THEN "done" ELSE "kept"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, target, adoptCount>>

(* 4a. Env.post -> checkedRecipients passes and spawns AMQ.Post
 * (internal/app/managed.go:288, internal/app/gateway.go:290-338). *)
StartAMQPost ==
    /\ sendPc = "kept"
    /\ target \in P
    /\ (target = "p1" \/ pState["p2"] = "live")
    /\ sendPc' = "posting"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 4b. Env.post -> checkedRecipients refuses when Hub peer p2 departed between
 * admits and checkedRecipients (gateway.go:49,328); managed.post:302-305 falls
 * back to routed_to: hub with the entry already durable in Hub inbox. *)
StartAMQPostRefused ==
    /\ sendPc = "kept"
    /\ target = "p2"
    /\ pState["p2"] /= "live"
    /\ target' = "hub"
    /\ sendPc' = "done"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, adoptCount>>

(* 5. AMQ.Post finishes writing the message into target's inbox/new
 * (internal/app/gateway.go:338). *)
AMQPostDeliver ==
    /\ sendPc = "posting"
    /\ target \in P
    /\ inbox' = [inbox EXCEPT ![target] = "unread"]
    /\ sendPc' = "post_done"
    /\ UNCHANGED <<pState, depPc, adoptSweep, redelivered, hubInboxKept, target, adoptCount>>

(* 6. managed.post runs repairWakers (internal/app/managed.go:317, 462-478) and
 * noteNarratorDelivery (managed.go:351): TRUE TO CODE, repairWakers skips any
 * recipient with !rec.Live() at managed.go:471 and never triggers redeliverFrom. *)
FinishNarratorPost ==
    /\ sendPc = "post_done"
    /\ sendPc' = "done"
    /\ UNCHANGED <<pState, depPc, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 7. Personal agent departs (Depart / Collect -> park -> releaseBound,
 * internal/app/lifecycle.go:161-193): lease ends with Unfinished = TRUE. *)
PersonalDepart(p) ==
    /\ pState[p] = "live"
    /\ depPc[p] = "none"
    /\ pState' = [pState EXCEPT ![p] = "departing"]
    /\ depPc' = [depPc EXCEPT ![p] = "scan"]
    /\ UNCHANGED <<adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 8a. finishDeparture -> redeliverFrom -> redeliverOne: scans amq.Unread,
 * acquires LockRedelivery, checks Redelivered, selects live peer via
 * mostRecentPersonal (internal/app/route.go:366, 390-421). *)
FinishDepScanSelect(p) ==
    /\ pState[p] = "departing"
    /\ depPc[p] = "scan"
    /\ LET q == Other(p) IN
       IF inbox[p] = "unread" /\ ~redelivered[p] /\ pState[q] = "live" THEN
           /\ RedelLockFree(p)
           /\ depPc' = [depPc EXCEPT ![p] = "redel_posting"]
       ELSE
           depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 8b. redeliverOne calls Env.post (Check: false, internal/app/route.go:441),
 * writing a failover copy to Other(p)'s inbox even if Other(p) departed
 * concurrently while redeliverOne was in flight. *)
RedelAMQWrite(p) ==
    /\ depPc[p] = "redel_posting"
    /\ LET q == Other(p) IN
       inbox' = [inbox EXCEPT ![q] = IF @ = "empty" THEN "unread" ELSE @]
    /\ depPc' = [depPc EXCEPT ![p] = "redel_record"]
    /\ UNCHANGED <<pState, adoptSweep, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 8c. redeliverOne records Store.PutRedelivery (internal/app/route.go:451)
 * and releases LockRedelivery. *)
RedelPutRecord(p) ==
    /\ depPc[p] = "redel_record"
    /\ redelivered' = [redelivered EXCEPT ![p] = TRUE]
    /\ depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, adoptSweep, inbox, hubInboxKept, sendPc, target, adoptCount>>

(* 8d. finishDeparture calls Store.FinishDeparture(p) (internal/app/lifecycle.go:299),
 * clearing Unfinished = FALSE. *)
StoreFinishDeparture(p) ==
    /\ pState[p] = "departing"
    /\ depPc[p] = "finishing"
    /\ pState' = [pState EXCEPT ![p] = "departed"]
    /\ depPc' = [depPc EXCEPT ![p] = "none"]
    /\ UNCHANGED <<adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 9a. A departed personal agent is adopted (even if its peer is already live,
 * internal/app/adopt.go:380-384, 509-519), scheduling redeliverPending. *)
AdoptPersonal(p) ==
    /\ pState[p] = "departed"
    /\ depPc[p] = "none"
    /\ adoptSweep[p] = "none"
    /\ adoptCount < 1
    /\ pState' = [pState EXCEPT ![p] = "live"]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "scan"]
    /\ adoptCount' = adoptCount + 1
    /\ UNCHANGED <<depPc, inbox, redelivered, hubInboxKept, sendPc, target>>

(* 9b. redeliverPending scans departed Hub peers and selects a live target via
 * mostRecentPersonal under LockRedelivery (internal/app/route.go:418, 458-481). *)
AdoptSweepSelect(p) ==
    /\ adoptSweep[p] = "scan"
    /\ LET q == Other(p) IN
       IF pState[q] /= "live" /\ inbox[q] = "unread" /\ ~redelivered[q] /\ pState[p] = "live" THEN
           /\ RedelLockFree(q)
           /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_posting"]
       ELSE
           adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 9c. redeliverPending -> redeliverOne writes failover copy to p's inbox
 * (internal/app/route.go:441). *)
AdoptSweepAMQWrite(p) ==
    /\ adoptSweep[p] = "redel_posting"
    /\ inbox' = [inbox EXCEPT ![p] = IF @ = "empty" THEN "unread" ELSE @]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_record"]
    /\ UNCHANGED <<pState, depPc, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 9d. redeliverPending -> redeliverOne records Store.PutRedelivery
 * (internal/app/route.go:451) and releases LockRedelivery. *)
AdoptSweepPutRecord(p) ==
    /\ adoptSweep[p] = "redel_record"
    /\ redelivered' = [redelivered EXCEPT ![Other(p)] = TRUE]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, inbox, hubInboxKept, sendPc, target, adoptCount>>

(* 10. A live personal agent drains/reads its unread mail (managed.drain). *)
PersonalRead(p) ==
    /\ pState[p] = "live"
    /\ inbox[p] = "unread"
    /\ inbox' = [inbox EXCEPT ![p] = "read"]
    /\ UNCHANGED <<pState, depPc, adoptSweep, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 11. Periodic Collect on finished departures is a no-op (lifecycle.go:402);
 * also serves as stuttering step for valid quiescent states so NoDeadlock holds. *)
Done ==
    /\ sendPc \in {"done", "refused"}
    /\ \A p \in P : depPc[p] = "none" /\ adoptSweep[p] = "none"
    /\ UNCHANGED vars

Next ==
    \/ RouteNarratorMail
    \/ AdmitsPass
    \/ AdmitsRefuse
    \/ KeepInHubInbox
    \/ StartAMQPost
    \/ StartAMQPostRefused
    \/ AMQPostDeliver
    \/ FinishNarratorPost
    \/ \E p \in P : PersonalDepart(p)
    \/ \E p \in P : FinishDepScanSelect(p)
    \/ \E p \in P : RedelAMQWrite(p)
    \/ \E p \in P : RedelPutRecord(p)
    \/ \E p \in P : StoreFinishDeparture(p)
    \/ \E p \in P : AdoptPersonal(p)
    \/ \E p \in P : AdoptSweepSelect(p)
    \/ \E p \in P : AdoptSweepAMQWrite(p)
    \/ \E p \in P : AdoptSweepPutRecord(p)
    \/ \E p \in P : PersonalRead(p)
    \/ Done

FairSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(RouteNarratorMail)
    /\ WF_vars(AdmitsPass)
    /\ WF_vars(AdmitsRefuse)
    /\ WF_vars(KeepInHubInbox)
    /\ WF_vars(StartAMQPost)
    /\ WF_vars(StartAMQPostRefused)
    /\ WF_vars(AMQPostDeliver)
    /\ WF_vars(FinishNarratorPost)
    /\ \A p \in P : WF_vars(FinishDepScanSelect(p))
    /\ \A p \in P : WF_vars(RedelAMQWrite(p))
    /\ \A p \in P : WF_vars(RedelPutRecord(p))
    /\ \A p \in P : WF_vars(StoreFinishDeparture(p))
    /\ \A p \in P : WF_vars(AdoptSweepSelect(p))
    /\ \A p \in P : WF_vars(AdoptSweepAMQWrite(p))
    /\ \A p \in P : WF_vars(AdoptSweepPutRecord(p))

(* ============================ PROPERTIES ============================ *)

TypeOK ==
    /\ pState \in [P -> {"live", "departing", "departed"}]
    /\ depPc \in [P -> {"none", "scan", "redel_posting", "redel_record", "finishing"}]
    /\ adoptSweep \in [P -> {"none", "scan", "redel_posting", "redel_record"}]
    /\ inbox \in [P -> {"empty", "unread", "read"}]
    /\ redelivered \in [P -> BOOLEAN]
    /\ hubInboxKept \in BOOLEAN
    /\ sendPc \in {"init", "routed", "admitted", "kept", "posting", "post_done", "done", "refused"}
    /\ target \in {"none", "hub"} \cup P
    /\ adoptCount \in 0..1

(* Safety 1: Every completed Hub-linked narrator send is durably visible in
 * the Hub inbox (ReadHubInbox), even if every personal agent departed. *)
HubInboxAlwaysVisible ==
    sendPc = "done" => hubInboxKept

(* Safety 2: A pre-append gateway refusal keeps nothing in the Hub inbox and
 * delivers nothing to AMQ (managed.go:207-209). *)
RefusedNeverKeepsOrDelivers ==
    sendPc = "refused" => (~hubInboxKept /\ inbox["p1"] = "empty" /\ inbox["p2"] = "empty")

(* Safety 3: Once AMQ delivered the message, it never vanishes from all
 * mailboxes (it stays unread in some mailbox or has been read). *)
NoSilentAmqDrop ==
    (sendPc = "done" /\ target /= "hub") => (\E p \in P : inbox[p] /= "empty")

MessageVisibleToLiveOrRead ==
    \E p \in P : inbox[p] = "read" \/ (pState[p] = "live" /\ inbox[p] = "unread")

(* Liveness: Whenever a narrator message finished AMQ delivery (target /= "hub")
 * and at least one Hub personal agent is live, eventually either a live
 * personal agent holds/has read the message in AMQ, or all personal agents
 * have departed. *)
EventualPersonalFailover ==
    []( (sendPc = "done" /\ target /= "hub" /\ \E p \in P : pState[p] = "live")
        => <>( MessageVisibleToLiveOrRead \/ \A p \in P : pState[p] /= "live" ) )

=============================================================================
