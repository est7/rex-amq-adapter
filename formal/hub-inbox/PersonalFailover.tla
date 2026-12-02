------------------------- MODULE PersonalFailover -------------------------
(*
 * TLA+ specification of Hub narrator-to-personal routing, pre-append vs
 * post-append gateway checks, and personal-agent departure / adoption failover
 * in rex-amq-adapter.
 *
 * Sync commit: 7892076d0a50b84f85256fce0d2239b8d5d355ce
 *
 * Covered source files and functions:
 *   - internal/app/route.go:
 *       routeNarratorMail, livePersonal, mostRecentPersonal,
 *       redeliverFrom / redeliverFromTargets (amq.Unread scan :375),
 *       redeliverOne (outer follow-up loop outside LockRedelivery :402-421),
 *       redeliverOneStep (LockRedelivery :426, Redelivered :432, ReadHeader :435,
 *       mostRecentPersonal :454, Env.post :477, PutRedelivery :487),
 *       redeliverPending (:497-520)
 *   - internal/app/managed.go:
 *       managed.post (routeNarratorMail :187, admits :207, keepNarratorMail :242,
 *       Env.post :288, repairWakers :317/:465-481, noteNarratorDelivery :351,
 *       failoverDepartedPersonal :356-358/:487-520)
 *   - internal/app/gateway.go:
 *       gatewayEndpoint (:46-59), admits (:277-288), Env.post / checkedRecipients (:259-357)
 *   - internal/core/hub.go:
 *       LinkMatchesPersonal (:43-45)
 *   - internal/app/lifecycle.go:
 *       Depart, park, finishDeparture (LockHandle :263, sameDeparture :273,
 *       redeliverFrom :287, sameDeparture :296, Store.FinishDeparture :299),
 *       collectOne (:397-416, including post-departure redeliverFrom safety net :407-411)
 *   - internal/app/adopt.go:
 *       Adopt (AcquireLease :443, provisionHeld / LockHandle :488/:530,
 *       finishAdoption :509, redeliverPending :516-519)
 *   - internal/store/hubinbox.go:
 *       AppendHubInbox
 *
 * Scope & bounds:
 *   - Models one Hub-linked narrator sending one message via `--to personal`
 *     with two Hub personal agents P = {"p1", "p2"} ("p1" is PreferredPersonal
 *     and the link's opening session l.Personal; "p2" is a Hub peer).
 *   - Models separate indivisible steps for pre-append admits(o), AppendHubInbox,
 *     Env.post checkedRecipients, AMQ inbox write, managed.post's post-delivery
 *     failoverDepartedPersonal check and split-step redeliverFrom/redeliverOne,
 *     and for finishDeparture and redeliverPending: unread snapshot scan, per-ID
 *     LockRedelivery + recheck + mostRecentPersonal selection, AMQ redelivery
 *     write, PutRedelivery, post-redelivery target liveness recheck outside
 *     LockRedelivery (follow-up hop), and sameDeparture-guarded Store.FinishDeparture.
 *   - Separates AdoptPersonal lease publication (AcquireLease under LockLifecycle,
 *     immediately visible to routing) from AdoptProvision (LockHandle-gated
 *     provisionHeld + finishAdoption) before redeliverPending can run.
 *   - FairSpec proves EventualPersonalFailover holds without assuming periodic
 *     Collect fires (collectOne's redeliverFrom at lifecycle.go:407-411 is an
 *     additional crash-recovery safety net, never a liveness crutch).
 *   - Bounds re-adoption to at most one AdoptPersonal step (adoptCount <= 1),
 *     permitted from both departed and unfinished-departure states even while
 *     the peer personal agent is live.
 *   - Excludes 7-day ReserveFor identity expiry (forgetIfOver).
 *)
EXTENDS Naturals

P == {"p1", "p2"}
Other(p) == IF p = "p1" THEN "p2" ELSE "p1"

VARIABLES
    pState,           \* [P -> {"live", "departing", "departed"}]
    depPc,            \* [P -> {"none", "scan", "redel_select", "redel_posting", "redel_record", "redel_recheck", "redel_hop_select", "redel_hop_posting", "redel_hop_record", "finishing"}]
    depSuperseded,    \* [P -> BOOLEAN]: a newer AdoptPersonal superseded p's unfinished departure
    adoptSweep,       \* [P -> {"none", "provisioning", "scan", "redel_select", "redel_posting", "redel_record", "redel_recheck", "redel_hop_select", "redel_hop_posting", "redel_hop_record"}]
    inbox,            \* [P -> {"empty", "unread", "read"}]
    redelivered,      \* [P -> BOOLEAN]: Store.Redelivered for the copy in p's inbox
    hubInboxKept,     \* BOOLEAN: entry durably appended to Hub inbox.jsonl
    sendPc,           \* "init" | "routed" | "admitted" | "kept" | "posting" | "post_done" | "failover_scan" | "failover_select" | "failover_posting" | "failover_record" | "failover_recheck" | "done" | "refused"
    target,           \* "none" | "hub" | P
    postFailoverLeft, \* "none" | P: departed recipient being failed over by managed.post
    adoptCount        \* 0..1: bound on AdoptPersonal transitions

vars == <<
    pState, depPc, depSuperseded, adoptSweep, inbox, redelivered,
    hubInboxKept, sendPc, target, postFailoverLeft, adoptCount
>>

\* LockRedelivery(id) for the message in q's mailbox (internal/app/route.go:426).
RedelLockFree(q) ==
    /\ depPc[q] \notin {"redel_posting", "redel_record"}
    /\ depPc[Other(q)] \notin {"redel_hop_posting", "redel_hop_record"}
    /\ adoptSweep[Other(q)] \notin {"redel_posting", "redel_record"}
    /\ adoptSweep[q] \notin {"redel_hop_posting", "redel_hop_record"}
    /\ ~(sendPc \in {"failover_posting", "failover_record"} /\ postFailoverLeft = q)

\* LockHandle(p) is held by finishDeparture(p) from lifecycle.go:263 through :299
\* once FinishDepScan enters the function body and continues past :273.
HandleLockHeldByFinisher(p) ==
    depPc[p] \in {
        "redel_select", "redel_posting", "redel_record", "redel_recheck",
        "redel_hop_select", "redel_hop_posting", "redel_hop_record", "finishing"
    }

Init ==
    /\ pState \in {
           [p \in P |-> "live"],
           [p \in P |-> IF p = "p1" THEN "live" ELSE "departed"],
           [p \in P |-> IF p = "p2" THEN "live" ELSE "departed"],
           [p \in P |-> "departed"]
       }
    /\ depPc = [p \in P |-> "none"]
    /\ depSuperseded = [p \in P |-> FALSE]
    /\ adoptSweep = [p \in P |-> "none"]
    /\ inbox = [p \in P |-> "empty"]
    /\ redelivered = [p \in P |-> FALSE]
    /\ hubInboxKept = FALSE
    /\ sendPc = "init"
    /\ target = "none"
    /\ postFailoverLeft = "none"
    /\ adoptCount = 0

(* 1. routeNarratorMail -> livePersonal (internal/app/route.go:148-167, 213-272):
 * chooses preferred personal "p1" if live, else live peer "p2", else "hub". *)
RouteNarratorMail ==
    /\ sendPc = "init"
    /\ target' = IF pState["p1"] = "live" THEN "p1"
                 ELSE IF pState["p2"] = "live" THEN "p2"
                 ELSE "hub"
    /\ sendPc' = "routed"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, postFailoverLeft, adoptCount>>

(* 2a. Pre-append gateway check admits(o) passes (internal/app/managed.go:207,
 * gateway.go:46-55, 277-288, core/hub.go:43-45):
 * - target = "hub" has empty o.To -> passes.
 * - target = "p1" (session l.Personal) matches LinkMatchesPersonal even after !Live().
 * - target = "p2" requires p2 live so gatewayEndpoint populates ep.Hub. *)
AdmitsPass ==
    /\ sendPc = "routed"
    /\ (target \in {"hub", "p1"} \/ pState["p2"] = "live")
    /\ sendPc' = "admitted"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 2b. Pre-append gateway check admits(o) refuses when non-preferred Hub peer p2
 * departed between routeNarratorMail and admits (internal/app/managed.go:207-209):
 * returns ErrRefused before AppendHubInbox; nothing is kept or delivered. *)
AdmitsRefuse ==
    /\ sendPc = "routed"
    /\ target = "p2"
    /\ pState["p2"] /= "live"
    /\ sendPc' = "refused"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 3. keepNarratorMail -> AppendHubInbox (internal/app/managed.go:242,
 * internal/store/hubinbox.go:125-195): durably writes entry before any AMQ
 * delivery. When target = "hub", settles Hub-only with no AMQ post. *)
KeepInHubInbox ==
    /\ sendPc = "admitted"
    /\ hubInboxKept' = TRUE
    /\ sendPc' = IF target = "hub" THEN "done" ELSE "kept"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, target, postFailoverLeft, adoptCount>>

(* 4a. Env.post -> checkedRecipients passes and spawns AMQ.Post
 * (internal/app/managed.go:288, internal/app/gateway.go:290-338). *)
StartAMQPost ==
    /\ sendPc = "kept"
    /\ target \in P
    /\ (target = "p1" \/ pState["p2"] = "live")
    /\ sendPc' = "posting"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 4b. Env.post -> checkedRecipients refuses when Hub peer p2 departed between
 * admits and checkedRecipients (gateway.go:49,328); managed.post:302-305 falls
 * back to routed_to: hub with the entry already durable in Hub inbox. *)
StartAMQPostRefused ==
    /\ sendPc = "kept"
    /\ target = "p2"
    /\ pState["p2"] /= "live"
    /\ target' = "hub"
    /\ sendPc' = "done"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, postFailoverLeft, adoptCount>>

(* 5. AMQ.Post finishes writing the message into target's inbox/new
 * (internal/app/gateway.go:338). *)
AMQPostDeliver ==
    /\ sendPc = "posting"
    /\ target \in P
    /\ inbox' = [inbox EXCEPT ![target] = "unread"]
    /\ sendPc' = "post_done"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, redelivered, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 6a. managed.post runs repairWakers (:317), noteNarratorDelivery (:351), and
 * failoverDepartedPersonal (:356-358, :487-520), inspecting e.agentOf(target):
 * if target is live, send completes; if !rec.Live(), enters redeliverFromTargets. *)
FinishNarratorPost ==
    /\ sendPc = "post_done"
    /\ target \in P
    /\ IF pState[target] = "live" THEN
           /\ sendPc' = "done"
           /\ postFailoverLeft' = "none"
       ELSE
           /\ sendPc' = "failover_scan"
           /\ postFailoverLeft' = target
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 6b. failoverDepartedPersonal -> redeliverFromTargets snapshots amq.Unread
 * (internal/app/route.go:370-378). *)
PostFailoverScan ==
    /\ sendPc = "failover_scan"
    /\ postFailoverLeft \in P
    /\ IF inbox[postFailoverLeft] = "unread" THEN
           /\ sendPc' = "failover_select"
           /\ UNCHANGED postFailoverLeft
       ELSE
           /\ sendPc' = "done"
           /\ postFailoverLeft' = "none"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 6c. failoverDepartedPersonal -> redeliverOneStep acquires LockRedelivery,
 * rechecks Redelivered + ReadHeader, and selects live peer via mostRecentPersonal
 * (internal/app/route.go:423-457). *)
PostFailoverLockSelect ==
    /\ sendPc = "failover_select"
    /\ postFailoverLeft \in P
    /\ RedelLockFree(postFailoverLeft)
    /\ LET left == postFailoverLeft
           q == Other(left) IN
       IF inbox[left] = "unread" /\ ~redelivered[left] /\ pState[q] = "live" THEN
           IF pState[left] = "live" THEN
               \/ (sendPc' = "failover_posting" /\ UNCHANGED postFailoverLeft)
               \/ (sendPc' = "done" /\ postFailoverLeft' = "none")
           ELSE
               /\ sendPc' = "failover_posting"
               /\ UNCHANGED postFailoverLeft
       ELSE
           /\ sendPc' = "done"
           /\ postFailoverLeft' = "none"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 6d. failoverDepartedPersonal -> redeliverOneStep calls Env.post writing a
 * failover copy to Other(postFailoverLeft) (internal/app/route.go:477). *)
PostFailoverAMQWrite ==
    /\ sendPc = "failover_posting"
    /\ postFailoverLeft \in P
    /\ LET q == Other(postFailoverLeft) IN
       inbox' = [inbox EXCEPT ![q] = IF @ = "empty" THEN "unread" ELSE @]
    /\ sendPc' = "failover_record"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, redelivered, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 6e. failoverDepartedPersonal -> redeliverOneStep records Store.PutRedelivery
 * and releases LockRedelivery (internal/app/route.go:487). *)
PostFailoverPutRecord ==
    /\ sendPc = "failover_record"
    /\ postFailoverLeft \in P
    /\ redelivered' = [redelivered EXCEPT ![postFailoverLeft] = TRUE]
    /\ sendPc' = "failover_recheck"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, hubInboxKept, target, postFailoverLeft, adoptCount>>

(* 6f. redeliverOne outer loop checks e.agentOf(targetHandle) outside
 * LockRedelivery (internal/app/route.go:409-419): if the failover target itself
 * departed mid-Env.post, chains another hop from it; otherwise finishes. *)
PostFailoverRecheck ==
    /\ sendPc = "failover_recheck"
    /\ postFailoverLeft \in P
    /\ LET q == Other(postFailoverLeft) IN
       IF pState[q] /= "live" THEN
           /\ sendPc' = "failover_select"
           /\ postFailoverLeft' = q
       ELSE
           /\ sendPc' = "done"
           /\ postFailoverLeft' = "none"
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 7. Personal agent departs (Depart / Collect -> park -> releaseBound,
 * internal/app/lifecycle.go:161-193): lease ends with Unfinished = TRUE. *)
PersonalDepart(p) ==
    /\ pState[p] = "live"
    /\ depPc[p] = "none"
    /\ pState' = [pState EXCEPT ![p] = "departing"]
    /\ depPc' = [depPc EXCEPT ![p] = "scan"]
    /\ UNCHANGED <<depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8a. finishDeparture acquires LockHandle(p) (lifecycle.go:263), checks
 * sameDeparture (:273), and snapshots amq.Unread(root, p) (route.go:375).
 * If superseded, it releases LockHandle(p) and exits leaving the newer lease
 * untouched; otherwise it holds LockHandle(p) until StoreFinishDeparture. *)
FinishDepScan(p) ==
    /\ depPc[p] = "scan"
    /\ IF pState[p] /= "departing" \/ depSuperseded[p] THEN
           /\ depPc' = [depPc EXCEPT ![p] = "none"]
           /\ depSuperseded' = [depSuperseded EXCEPT ![p] = FALSE]
       ELSE IF inbox[p] = "unread" THEN
           /\ depPc' = [depPc EXCEPT ![p] = "redel_select"]
           /\ UNCHANGED depSuperseded
       ELSE
           /\ depPc' = [depPc EXCEPT ![p] = "finishing"]
           /\ UNCHANGED depSuperseded
    /\ UNCHANGED <<pState, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8b. redeliverOneStep acquires LockRedelivery(id), rechecks Redelivered(id) and
 * amq.ReadHeader(BoxUnread, id), and selects the then-live peer via
 * mostRecentPersonal (internal/app/route.go:426-457), while finishDeparture
 * continues holding LockHandle(p). *)
FinishDepLockSelect(p) ==
    /\ depPc[p] = "redel_select"
    /\ RedelLockFree(p)
    /\ LET q == Other(p) IN
       IF inbox[p] = "unread" /\ ~redelivered[p] /\ pState[q] = "live" THEN
           IF pState[p] = "live" THEN
               \* Both p (re-adopted) and q are live: mostRecentPersonal picks
               \* either q (proceeds) or p (target == left -> skips, route.go:455).
               depPc' \in {
                   [depPc EXCEPT ![p] = "redel_posting"],
                   [depPc EXCEPT ![p] = "finishing"]
               }
           ELSE
               depPc' = [depPc EXCEPT ![p] = "redel_posting"]
       ELSE
           depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8c. redeliverOneStep calls Env.post (Check: false, internal/app/route.go:477),
 * writing a failover copy to Other(p)'s inbox even if Other(p) departed
 * concurrently while redeliverOneStep was in flight. *)
RedelAMQWrite(p) ==
    /\ depPc[p] = "redel_posting"
    /\ LET q == Other(p) IN
       inbox' = [inbox EXCEPT ![q] = IF @ = "empty" THEN "unread" ELSE @]
    /\ depPc' = [depPc EXCEPT ![p] = "redel_record"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8d. redeliverOneStep records Store.PutRedelivery (internal/app/route.go:487)
 * and releases LockRedelivery before redeliverOne checks target liveness. *)
RedelPutRecord(p) ==
    /\ depPc[p] = "redel_record"
    /\ redelivered' = [redelivered EXCEPT ![p] = TRUE]
    /\ depPc' = [depPc EXCEPT ![p] = "redel_recheck"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, inbox, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8e. redeliverOne checks e.agentOf(Other(p)) outside LockRedelivery
 * (internal/app/route.go:411-418): if Other(p) departed mid-post, chains a
 * follow-up hop from Other(p); otherwise proceeds to StoreFinishDeparture. *)
RedelRecheck(p) ==
    /\ depPc[p] = "redel_recheck"
    /\ IF pState[Other(p)] /= "live" THEN
           depPc' = [depPc EXCEPT ![p] = "redel_hop_select"]
       ELSE
           depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8f-h. Chained follow-up hop inside redeliverOne when Other(p) departed mid-post
 * (acquires LockRedelivery(Other(p)) after LockRedelivery(p) was released). *)
RedelHopLockSelect(p) ==
    /\ depPc[p] = "redel_hop_select"
    /\ LET q == Other(p) IN
       /\ RedelLockFree(q)
       /\ IF inbox[q] = "unread" /\ ~redelivered[q] /\ pState[p] = "live" THEN
              IF pState[q] = "live" THEN
                  depPc' \in {
                      [depPc EXCEPT ![p] = "redel_hop_posting"],
                      [depPc EXCEPT ![p] = "finishing"]
                  }
              ELSE
                  depPc' = [depPc EXCEPT ![p] = "redel_hop_posting"]
          ELSE
              depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

RedelHopAMQWrite(p) ==
    /\ depPc[p] = "redel_hop_posting"
    /\ inbox' = [inbox EXCEPT ![p] = IF @ = "empty" THEN "unread" ELSE @]
    /\ depPc' = [depPc EXCEPT ![p] = "redel_hop_record"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

RedelHopPutRecord(p) ==
    /\ depPc[p] = "redel_hop_record"
    /\ redelivered' = [redelivered EXCEPT ![Other(p)] = TRUE]
    /\ depPc' = [depPc EXCEPT ![p] = "finishing"]
    /\ UNCHANGED <<pState, depSuperseded, adoptSweep, inbox, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 8i. finishDeparture rechecks sameDeparture(now, rec) under LockLifecycle
 * before calling Store.FinishDeparture(p) (internal/app/lifecycle.go:291-299),
 * then releases LockHandle(p). A superseded finisher leaves the newer lease
 * untouched. *)
StoreFinishDeparture(p) ==
    /\ depPc[p] = "finishing"
    /\ IF pState[p] = "departing" /\ ~depSuperseded[p] THEN
           pState' = [pState EXCEPT ![p] = "departed"]
       ELSE
           UNCHANGED pState
    /\ depPc' = [depPc EXCEPT ![p] = "none"]
    /\ depSuperseded' = [depSuperseded EXCEPT ![p] = FALSE]
    /\ UNCHANGED <<adoptSweep, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9a. Adopt publishes the new live lease under LockLifecycle without taking
 * LockHandle(p) (internal/app/adopt.go:443). Routing sees the live lease
 * immediately, while provisioning and the post-adoption sweep wait in
 * "provisioning" until LockHandle(p) is free. *)
AdoptPersonal(p) ==
    /\ pState[p] \in {"departing", "departed"}
    /\ adoptSweep[p] = "none"
    /\ adoptCount < 1
    /\ pState' = [pState EXCEPT ![p] = "live"]
    /\ depSuperseded' = [depSuperseded EXCEPT ![p] = (depPc[p] /= "none")]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "provisioning"]
    /\ adoptCount' = adoptCount + 1
    /\ UNCHANGED <<depPc, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft>>

(* 9b. Adopt runs provisionHeld under LockHandle(p) (adopt.go:488, 530) and
 * completes finishAdoption (:509) before scheduling redeliverPending (:518).
 * Blocked while an old finishDeparture still holds LockHandle(p); if p already
 * departed before finishAdoption, adoption aborts without sweeping (:500-511). *)
AdoptProvision(p) ==
    /\ adoptSweep[p] = "provisioning"
    /\ ~HandleLockHeldByFinisher(p)
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = IF pState[p] = "live" THEN "scan" ELSE "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9c. redeliverPending scans departed Hub peers and snapshots amq.Unread
 * candidate IDs (internal/app/route.go:497-520, 370-378). *)
AdoptSweepScan(p) ==
    /\ adoptSweep[p] = "scan"
    /\ LET q == Other(p) IN
       IF pState[q] /= "live" /\ inbox[q] = "unread" THEN
           adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_select"]
       ELSE
           adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9d. redeliverPending -> redeliverOneStep acquires LockRedelivery(q), rechecks
 * Redelivered(id) and amq.ReadHeader(BoxUnread, id), and selects the then-live
 * peer via mostRecentPersonal (internal/app/route.go:426-457). *)
AdoptSweepLockSelect(p) ==
    /\ adoptSweep[p] = "redel_select"
    /\ LET q == Other(p) IN
       /\ RedelLockFree(q)
       /\ IF inbox[q] = "unread" /\ ~redelivered[q] /\ pState[p] = "live" THEN
              IF pState[q] = "live" THEN
                  adoptSweep' \in {
                      [adoptSweep EXCEPT ![p] = "redel_posting"],
                      [adoptSweep EXCEPT ![p] = "none"]
                  }
              ELSE
                  adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_posting"]
          ELSE
              adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9e. redeliverPending -> redeliverOneStep writes failover copy to p's inbox
 * (internal/app/route.go:477). *)
AdoptSweepAMQWrite(p) ==
    /\ adoptSweep[p] = "redel_posting"
    /\ inbox' = [inbox EXCEPT ![p] = IF @ = "empty" THEN "unread" ELSE @]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_record"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9f. redeliverPending -> redeliverOneStep records Store.PutRedelivery
 * (internal/app/route.go:487) and releases LockRedelivery. *)
AdoptSweepPutRecord(p) ==
    /\ adoptSweep[p] = "redel_record"
    /\ redelivered' = [redelivered EXCEPT ![Other(p)] = TRUE]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_recheck"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 9g-j. redeliverOne outer loop checks e.agentOf(p) outside LockRedelivery
 * (internal/app/route.go:411-418) and chains a follow-up hop if p departed mid-post. *)
AdoptSweepRecheck(p) ==
    /\ adoptSweep[p] = "redel_recheck"
    /\ IF pState[p] /= "live" THEN
           adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_hop_select"]
       ELSE
           adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

AdoptSweepHopLockSelect(p) ==
    /\ adoptSweep[p] = "redel_hop_select"
    /\ RedelLockFree(p)
    /\ LET q == Other(p) IN
       IF inbox[p] = "unread" /\ ~redelivered[p] /\ pState[q] = "live" THEN
           IF pState[p] = "live" THEN
               adoptSweep' \in {
                   [adoptSweep EXCEPT ![p] = "redel_hop_posting"],
                   [adoptSweep EXCEPT ![p] = "none"]
               }
           ELSE
               adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_hop_posting"]
       ELSE
           adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

AdoptSweepHopAMQWrite(p) ==
    /\ adoptSweep[p] = "redel_hop_posting"
    /\ LET q == Other(p) IN
       inbox' = [inbox EXCEPT ![q] = IF @ = "empty" THEN "unread" ELSE @]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "redel_hop_record"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

AdoptSweepHopPutRecord(p) ==
    /\ adoptSweep[p] = "redel_hop_record"
    /\ redelivered' = [redelivered EXCEPT ![p] = TRUE]
    /\ adoptSweep' = [adoptSweep EXCEPT ![p] = "none"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, inbox, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 10. A live personal agent drains/reads its unread mail (managed.drain). *)
PersonalRead(p) ==
    /\ pState[p] = "live"
    /\ inbox[p] = "unread"
    /\ inbox' = [inbox EXCEPT ![p] = "read"]
    /\ UNCHANGED <<pState, depPc, depSuperseded, adoptSweep, redelivered, hubInboxKept, sendPc, target, postFailoverLeft, adoptCount>>

(* 11. Valid quiescent end state (NoDeadlock stuttering step). Note: periodic
 * Collect -> collectOne (lifecycle.go:407-411) also calls redeliverFrom on
 * finished departed personal agents as a crash-recovery safety net; FairSpec
 * omits Collect fairness so liveness holds even without Collect running. *)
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
    \/ PostFailoverScan
    \/ PostFailoverLockSelect
    \/ PostFailoverAMQWrite
    \/ PostFailoverPutRecord
    \/ PostFailoverRecheck
    \/ \E p \in P : PersonalDepart(p)
    \/ \E p \in P : FinishDepScan(p)
    \/ \E p \in P : FinishDepLockSelect(p)
    \/ \E p \in P : RedelAMQWrite(p)
    \/ \E p \in P : RedelPutRecord(p)
    \/ \E p \in P : RedelRecheck(p)
    \/ \E p \in P : RedelHopLockSelect(p)
    \/ \E p \in P : RedelHopAMQWrite(p)
    \/ \E p \in P : RedelHopPutRecord(p)
    \/ \E p \in P : StoreFinishDeparture(p)
    \/ \E p \in P : AdoptPersonal(p)
    \/ \E p \in P : AdoptProvision(p)
    \/ \E p \in P : AdoptSweepScan(p)
    \/ \E p \in P : AdoptSweepLockSelect(p)
    \/ \E p \in P : AdoptSweepAMQWrite(p)
    \/ \E p \in P : AdoptSweepPutRecord(p)
    \/ \E p \in P : AdoptSweepRecheck(p)
    \/ \E p \in P : AdoptSweepHopLockSelect(p)
    \/ \E p \in P : AdoptSweepHopAMQWrite(p)
    \/ \E p \in P : AdoptSweepHopPutRecord(p)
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
    /\ WF_vars(PostFailoverScan)
    /\ WF_vars(PostFailoverLockSelect)
    /\ WF_vars(PostFailoverAMQWrite)
    /\ WF_vars(PostFailoverPutRecord)
    /\ WF_vars(PostFailoverRecheck)
    /\ \A p \in P : WF_vars(FinishDepScan(p))
    /\ \A p \in P : WF_vars(FinishDepLockSelect(p))
    /\ \A p \in P : WF_vars(RedelAMQWrite(p))
    /\ \A p \in P : WF_vars(RedelPutRecord(p))
    /\ \A p \in P : WF_vars(RedelRecheck(p))
    /\ \A p \in P : WF_vars(RedelHopLockSelect(p))
    /\ \A p \in P : WF_vars(RedelHopAMQWrite(p))
    /\ \A p \in P : WF_vars(RedelHopPutRecord(p))
    /\ \A p \in P : WF_vars(StoreFinishDeparture(p))
    /\ \A p \in P : WF_vars(AdoptProvision(p))
    /\ \A p \in P : WF_vars(AdoptSweepScan(p))
    /\ \A p \in P : WF_vars(AdoptSweepLockSelect(p))
    /\ \A p \in P : WF_vars(AdoptSweepAMQWrite(p))
    /\ \A p \in P : WF_vars(AdoptSweepPutRecord(p))
    /\ \A p \in P : WF_vars(AdoptSweepRecheck(p))
    /\ \A p \in P : WF_vars(AdoptSweepHopLockSelect(p))
    /\ \A p \in P : WF_vars(AdoptSweepHopAMQWrite(p))
    /\ \A p \in P : WF_vars(AdoptSweepHopPutRecord(p))

(* ============================ PROPERTIES ============================ *)

TypeOK ==
    /\ pState \in [P -> {"live", "departing", "departed"}]
    /\ depPc \in [P -> {"none", "scan", "redel_select", "redel_posting", "redel_record", "redel_recheck", "redel_hop_select", "redel_hop_posting", "redel_hop_record", "finishing"}]
    /\ depSuperseded \in [P -> BOOLEAN]
    /\ adoptSweep \in [P -> {"none", "provisioning", "scan", "redel_select", "redel_posting", "redel_record", "redel_recheck", "redel_hop_select", "redel_hop_posting", "redel_hop_record"}]
    /\ inbox \in [P -> {"empty", "unread", "read"}]
    /\ redelivered \in [P -> BOOLEAN]
    /\ hubInboxKept \in BOOLEAN
    /\ sendPc \in {"init", "routed", "admitted", "kept", "posting", "post_done", "failover_scan", "failover_select", "failover_posting", "failover_record", "failover_recheck", "done", "refused"}
    /\ target \in {"none", "hub"} \cup P
    /\ postFailoverLeft \in {"none"} \cup P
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

(* Safety 4: Post-adoption redeliverPending never runs while a superseded
 * finishDeparture still holds LockHandle(p) (lifecycle.go:263, adopt.go:488,518,530). *)
AdoptSweepRespectsHandleLock ==
    \A p \in P :
        (depSuperseded[p] /\ HandleLockHeldByFinisher(p)) =>
            adoptSweep[p] \in {"none", "provisioning"}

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
