------------------------- MODULE PersonalFailover -------------------------
(*
 * TLA+ specification of Hub narrator-to-personal routing and personal-agent
 * departure failover in rex-amq-adapter.
 *
 * Sync commit: f7382c1505acc9a7f3ee5de73959371fe91d3a10
 *
 * Covered source files and functions:
 *   - internal/app/route.go:
 *       routeNarratorMail, livePersonal, mostRecentPersonal,
 *       redeliverFrom, redeliverOne, redeliverPending
 *   - internal/app/managed.go:
 *       managed.post (lines 184-355), repairWakers (lines 462-478)
 *   - internal/app/gateway.go:
 *       gatewayEndpoint (lines 46-59), Env.post / checkedRecipients (lines 259-357)
 *   - internal/core/hub.go:
 *       LinkMatchesPersonal (lines 43-45)
 *   - internal/app/lifecycle.go:
 *       Depart, park, finishDeparture (lines 262-300), collectOne (lines 397-411)
 *   - internal/app/adopt.go:
 *       Adopt -> redeliverPending (lines 516-519)
 *   - internal/store/hubinbox.go:
 *       AppendHubInbox
 *
 * Scope & bounds:
 *   - Models one Hub-linked narrator sending one message via `--to personal`
 *     with two Hub personal agents P = {"p1", "p2"} ("p1" is PreferredPersonal
 *     and the link's opening session l.Personal; "p2" is a Hub peer).
 *   - Bounds re-adoption to at most one AdoptPersonal step (adoptCount <= 1)
 *     to rule out infinite depart/adopt churn while still covering the 0-live
 *     pending-redelivery adoption path (redeliverPending).
 *   - Excludes 7-day ReserveFor identity expiry (forgetIfOver).
 *)
EXTENDS Naturals

P == {"p1", "p2"}
Other(p) == IF p = "p1" THEN "p2" ELSE "p1"

VARIABLES
    pState,        \* [P -> {"live", "departing", "departed"}]
    inbox,         \* [P -> {"empty", "unread", "read"}]
    redelivered,   \* [P -> BOOLEAN]: Store.Redelivered for the copy in p's inbox
    hubInboxKept,  \* BOOLEAN: entry durably appended to Hub inbox.jsonl
    sendPc,        \* "init" | "routed" | "kept" | "posting" | "post_done" | "done"
    target,        \* "none" | "hub" | P
    adoptCount     \* 0..1: bound on AdoptPersonal transitions

vars == <<pState, inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

Init ==
    /\ pState \in {
           [p \in P |-> "live"],
           [p \in P |-> IF p = "p1" THEN "live" ELSE "departed"],
           [p \in P |-> "departed"]
       }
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
    /\ UNCHANGED <<pState, inbox, redelivered, hubInboxKept, adoptCount>>

(* 2. keepNarratorMail -> AppendHubInbox (internal/app/managed.go:242,
 * internal/store/hubinbox.go:125-195): durably writes entry before any AMQ
 * delivery. When target = "hub", settles Hub-only with no AMQ post. *)
KeepInHubInbox ==
    /\ sendPc = "routed"
    /\ hubInboxKept' = TRUE
    /\ sendPc' = IF target = "hub" THEN "done" ELSE "kept"
    /\ UNCHANGED <<pState, inbox, redelivered, target, adoptCount>>

(* 3a. Env.post -> checkedRecipients passes and spawns AMQ.Post
 * (internal/app/gateway.go:290-338, internal/core/hub.go:44):
 * For target = "p1" (whose session is l.Personal), LinkMatchesPersonal still
 * matches even if p1 already departed; for target = "p2", gatewayEndpoint
 * clears ep.Hub once !Live(), so p2 must still be live at checkedRecipients. *)
StartAMQPost ==
    /\ sendPc = "kept"
    /\ target \in P
    /\ (pState[target] = "live" \/ target = "p1")
    /\ sendPc' = "posting"
    /\ UNCHANGED <<pState, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 3b. Env.post -> checkedRecipients refuses when Hub peer p2 departed before
 * checkedRecipients (gateway.go:49,328); managed.post:302-305 falls back to
 * routed_to: hub with the entry already durable in Hub inbox. *)
StartAMQPostRefused ==
    /\ sendPc = "kept"
    /\ target = "p2"
    /\ pState["p2"] /= "live"
    /\ target' = "hub"
    /\ sendPc' = "done"
    /\ UNCHANGED <<pState, inbox, redelivered, hubInboxKept, adoptCount>>

(* 4. AMQ.Post finishes writing the message into target's inbox/new
 * (internal/app/gateway.go:338). *)
AMQPostDeliver ==
    /\ sendPc = "posting"
    /\ target \in P
    /\ inbox' = [inbox EXCEPT ![target] = "unread"]
    /\ sendPc' = "post_done"
    /\ UNCHANGED <<pState, redelivered, hubInboxKept, target, adoptCount>>

(* 5. managed.post runs repairWakers (internal/app/managed.go:317, 462-478) and
 * noteNarratorDelivery (managed.go:351): TRUE TO CODE, repairWakers skips any
 * recipient with !rec.Live() at managed.go:471 and never triggers redeliverFrom. *)
FinishNarratorPost ==
    /\ sendPc = "post_done"
    /\ sendPc' = "done"
    /\ UNCHANGED <<pState, inbox, redelivered, hubInboxKept, target, adoptCount>>

(* 6. Personal agent departs (Depart / Collect -> park -> releaseBound,
 * internal/app/lifecycle.go:161-193): lease ends with Unfinished = TRUE. *)
PersonalDepart(p) ==
    /\ pState[p] = "live"
    /\ pState' = [pState EXCEPT ![p] = "departing"]
    /\ UNCHANGED <<inbox, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 7. finishDeparture runs redeliverFrom(ctx, p) then Store.FinishDeparture(p)
 * (internal/app/lifecycle.go:262-300, internal/app/route.go:361-452).
 * If p has an unread non-redelivered message and another personal agent is
 * live, redeliverOne copies it to that peer and records Store.PutRedelivery.
 * Otherwise (inbox still empty mid-delivery, or no live peer), FinishDeparture
 * still clears Unfinished = FALSE (pState[p] = "departed"). *)
FinishDeparture(p) ==
    /\ pState[p] = "departing"
    /\ LET q == Other(p) IN
       IF inbox[p] = "unread" /\ ~redelivered[p] /\ pState[q] = "live" THEN
           /\ inbox' = [inbox EXCEPT ![q] = IF @ = "empty" THEN "unread" ELSE @]
           /\ redelivered' = [redelivered EXCEPT ![p] = TRUE]
       ELSE
           UNCHANGED <<inbox, redelivered>>
    /\ pState' = [pState EXCEPT ![p] = "departed"]
    /\ UNCHANGED <<hubInboxKept, sendPc, target, adoptCount>>

(* 8. When no personal agent of the Hub is live, a departed personal agent is
 * adopted in the Hub and runs redeliverPending
 * (internal/app/adopt.go:516-519, internal/app/route.go:454-481): scans
 * departed peers in the Hub and redelivers any unread non-redelivered mail. *)
AdoptPersonal(p) ==
    /\ pState[p] = "departed"
    /\ \A r \in P : pState[r] /= "live"
    /\ adoptCount < 1
    /\ LET q == Other(p) IN
       /\ pState' = [pState EXCEPT ![p] = "live"]
       /\ IF pState[q] /= "live" /\ inbox[q] = "unread" /\ ~redelivered[q] THEN
              /\ inbox' = [inbox EXCEPT ![p] = IF @ = "empty" THEN "unread" ELSE @]
              /\ redelivered' = [redelivered EXCEPT ![q] = TRUE]
          ELSE
              UNCHANGED <<inbox, redelivered>>
    /\ adoptCount' = adoptCount + 1
    /\ UNCHANGED <<hubInboxKept, sendPc, target>>

(* 9. A live personal agent drains/reads its unread mail (managed.drain). *)
PersonalRead(p) ==
    /\ pState[p] = "live"
    /\ inbox[p] = "unread"
    /\ inbox' = [inbox EXCEPT ![p] = "read"]
    /\ UNCHANGED <<pState, redelivered, hubInboxKept, sendPc, target, adoptCount>>

(* 10. Periodic Collect on a finished departure is a no-op (lifecycle.go:402:
 * Collect only retries finishDeparture when Unfinished = TRUE). Also serves
 * as stuttering step for valid quiescent states so NoDeadlock holds. *)
Done ==
    /\ sendPc = "done"
    /\ \A p \in P : pState[p] /= "departing"
    /\ UNCHANGED vars

Next ==
    \/ RouteNarratorMail
    \/ KeepInHubInbox
    \/ StartAMQPost
    \/ StartAMQPostRefused
    \/ AMQPostDeliver
    \/ FinishNarratorPost
    \/ \E p \in P : PersonalDepart(p)
    \/ \E p \in P : FinishDeparture(p)
    \/ \E p \in P : AdoptPersonal(p)
    \/ \E p \in P : PersonalRead(p)
    \/ Done

FairSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(RouteNarratorMail)
    /\ WF_vars(KeepInHubInbox)
    /\ WF_vars(StartAMQPost)
    /\ WF_vars(StartAMQPostRefused)
    /\ WF_vars(AMQPostDeliver)
    /\ WF_vars(FinishNarratorPost)
    /\ \A p \in P : WF_vars(FinishDeparture(p))

(* ============================ PROPERTIES ============================ *)

TypeOK ==
    /\ pState \in [P -> {"live", "departing", "departed"}]
    /\ inbox \in [P -> {"empty", "unread", "read"}]
    /\ redelivered \in [P -> BOOLEAN]
    /\ hubInboxKept \in BOOLEAN
    /\ sendPc \in {"init", "routed", "kept", "posting", "post_done", "done"}
    /\ target \in {"none", "hub"} \cup P
    /\ adoptCount \in 0..1

(* Safety 1: Every completed Hub-linked narrator send is durably visible in
 * the Hub inbox (ReadHubInbox), even if every personal agent departed. *)
HubInboxAlwaysVisible ==
    sendPc = "done" => hubInboxKept

(* Safety 2: Once AMQ delivered the message, it is never vanished from all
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
