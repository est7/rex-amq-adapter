package core

import (
	"slices"
	"testing"
)

// TestCanExchangeExhaustive exhaustively verifies core.CanExchange across a
// complete finite equivalence-class domain of endpoints, operations, fence
// placements, and link sets against an independent specification oracle plus
// direct universal security invariants:
//
//  1. Addressed fence dominance (Server, SessionID, or Generation mismatch).
//  2. Unverified fail-closed for Personal and Narrator recipients.
//  3. Cross-Epic isolation across distinct sessions and servers.
//  4. Narrator OpControl-only outbound restriction and observation-only inbound.
//  5. Same-Hub and same-session Personal peer boundaries and OpOperatorRelay/OpNotify rules.
func TestCanExchangeExhaustive(t *testing.T) {
	const (
		srv1 = "unix:///rex-1.sock"
		srv2 = "unix:///rex-2.sock"

		sessA = "session:a"
		sessB = "session:b"

		hub1 = HubKey("unix:///rex-1.sock|/hub-1")
		hub2 = HubKey("unix:///rex-1.sock|/hub-2")
	)

	type placement struct {
		server  string
		session string
	}
	placements := []placement{
		{"", ""},       // completely unplaced
		{srv1, ""},     // server only (still unplaced)
		{"", sessA},    // session only (still unplaced)
		{srv1, sessA},  // placed on srv1 / sessA
		{srv1, sessB},  // placed on srv1 / sessB
		{srv2, sessA},  // placed on srv2 / sessA (same session id, different server)
	}

	roles := []string{
		"",
		"implementer",
		OrchestratorRole,
		PersonalRole,
		NarratorRole,
	}

	hubs := []HubKey{"", hub1, hub2}

	opKinds := []OpKind{
		OpSend,
		OpReply,
		OpControl,
		OpNotify,
		OpOperatorRelay,
	}

	linkSets := [][]Link{
		nil,
		// Single Hub-keyed link: hub1 <-> (srv1, sessA).
		{{Hub: hub1, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
		// Single session-keyed link: personal@(srv1, sessB) <-> epic@(srv1, sessA).
		{{Personal: SessionKey{Server: srv1, SessionID: sessB}, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
		// Multiple links mixing Hub-keyed, session-keyed, and cross-server Epics.
		{
			{Hub: hub1, Epic: SessionKey{Server: srv1, SessionID: sessA}},
			{Personal: SessionKey{Server: srv1, SessionID: sessA}, Epic: SessionKey{Server: srv1, SessionID: sessB}},
			{Hub: hub2, Epic: SessionKey{Server: srv2, SessionID: sessA}},
		},
		// Degenerate link whose Personal session is unplaced and Hub is empty: must never match.
		{{Personal: SessionKey{}, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
	}

	type addrMode int
	const (
		addrNil addrMode = iota
		addrMatch
		addrMismatchServer
		addrMismatchSession
		addrMismatchGeneration
	)
	addrModes := []addrMode{
		addrNil,
		addrMatch,
		addrMismatchServer,
		addrMismatchSession,
		addrMismatchGeneration,
	}

	// Build finite representative sender and recipient endpoint universes.
	// CanExchange inspects sender.Handle only via equality with recipient.Handle,
	// so fixing sender.Handle="h1" and varying recipient.Handle over {"h1","h2"}
	// covers both self and distinct-handle equivalence classes without loss.
	var senders []Endpoint
	for _, role := range roles {
		for _, p := range placements {
			for _, h := range hubs {
				// Non-personal endpoints never carry a Hub in gatewayEndpoint,
				// but testing all Hub values ensures CanExchange never leaks Hub
				// authority to non-personal roles either.
				senders = append(senders, Endpoint{
					Handle:     "h1",
					Role:       role,
					Server:     p.server,
					SessionID:  p.session,
					Generation: 1,
					Hub:        h,
				})
			}
		}
	}

	var recipients []Endpoint
	for _, handle := range []Handle{"h1", "h2"} {
		for _, role := range roles {
			for _, p := range placements {
				for _, lead := range []bool{false, true} {
					for _, h := range hubs {
						recipients = append(recipients, Endpoint{
							Handle:     handle,
							Role:       role,
							Server:     p.server,
							SessionID:  p.session,
							Generation: 1,
							Lead:       lead,
							Hub:        h,
						})
					}
				}
			}
		}
	}

	// Build the finite operation templates (before instantiating Addressed against recipient).
	type opTemplate struct {
		kind             OpKind
		controlRequestID string
		system           bool
		hub              HubKey
		unverified       bool
		addr             addrMode
	}
	var opTemplates []opTemplate
	for _, kind := range opKinds {
		reqIDs := []string{""}
		if kind == OpControl {
			reqIDs = []string{"", "req-1"}
		}
		opHubs := []HubKey{""}
		if kind == OpOperatorRelay {
			opHubs = []HubKey{"", hub1, hub2}
		}
		for _, reqID := range reqIDs {
			for _, sys := range []bool{false, true} {
				for _, oh := range opHubs {
					for _, unv := range []bool{false, true} {
						for _, am := range addrModes {
							opTemplates = append(opTemplates, opTemplate{
								kind:             kind,
								controlRequestID: reqID,
								system:           sys,
								hub:              oh,
								unverified:       unv,
								addr:             am,
							})
						}
					}
				}
			}
		}
	}

	makeAddressed := func(mode addrMode, recipient Endpoint) *Endpoint {
		switch mode {
		case addrNil:
			return nil
		case addrMatch:
			cp := recipient
			return &cp
		case addrMismatchServer:
			cp := recipient
			if cp.Server == srv1 {
				cp.Server = srv2
			} else {
				cp.Server = srv1
			}
			return &cp
		case addrMismatchSession:
			cp := recipient
			if cp.SessionID == sessA {
				cp.SessionID = sessB
			} else {
				cp.SessionID = sessA
			}
			return &cp
		case addrMismatchGeneration:
			cp := recipient
			cp.Generation = recipient.Generation + 1
			return &cp
		default:
			panic("unexpected addrMode")
		}
	}

	// Independent specification oracle derived directly from the gateway policy
	// rules rather than by mirroring CanExchange's branch layout.
	specDecision := func(sender, recipient Endpoint, op Operation, links []Link) Decision {
		// Rule 1: Addressed fence dominates every other rule.
		if op.Addressed != nil {
			if op.Addressed.Server != recipient.Server ||
				op.Addressed.SessionID != recipient.SessionID ||
				op.Addressed.Generation != recipient.Generation {
				return Decision{Allow: false, Reason: ReasonFenced}
			}
		}

		// Rule 2: Unverified mail fails closed for Personal and Narrator recipients.
		if op.Unverified && (recipient.Role == PersonalRole || recipient.Role == NarratorRole) {
			return Decision{Allow: false, Reason: ReasonUnverified}
		}

		recipientPlaced := recipient.Server != "" && recipient.SessionID != ""
		senderPlaced := sender.Server != "" && sender.SessionID != ""
		sameHandle := sender.Handle == recipient.Handle

		// Rule 3: System OpNotify to a Personal agent in its own name.
		if op.Kind == OpNotify && op.System && sameHandle && recipient.Role == PersonalRole {
			if !recipientPlaced {
				return Decision{Allow: false, Reason: ReasonUnplaced}
			}
			return Decision{Allow: true, Reason: ReasonNotify}
		}

		// Rule 4: OpOperatorRelay is dedicated to system self-relay to a placed, Hub-linked Narrator.
		if op.Kind == OpOperatorRelay {
			linkedToOpHub := op.Hub != "" && slices.ContainsFunc(links, func(l Link) bool {
				return l.Epic == recipient.Session() && l.Hub == op.Hub
			})
			if op.System && sameHandle && recipient.Role == NarratorRole && recipientPlaced && linkedToOpHub {
				return Decision{Allow: true, Reason: ReasonOperatorRelay}
			}
			return Decision{Allow: false, Reason: ReasonRelayNotLinked}
		}

		// Rule 5: Self-delivery (after fence, unverified, notify, and operator relay gates).
		if sameHandle {
			return Decision{Allow: true, Reason: ReasonSelf}
		}

		// Rule 6: Personal <-> Personal peer mail (same session or same non-empty Hub, ordinary non-system send/reply).
		if sender.Role == PersonalRole && recipient.Role == PersonalRole {
			if op.System || (op.Kind != OpSend && op.Kind != OpReply) {
				return Decision{Allow: false, Reason: ReasonPersonalOnly}
			}
			if !senderPlaced || !recipientPlaced {
				return Decision{Allow: false, Reason: ReasonUnplaced}
			}
			sameSession := sender.Session() == recipient.Session()
			sameHub := sender.Hub != "" && sender.Hub == recipient.Hub
			if sameSession || sameHub {
				return Decision{Allow: true, Reason: ReasonPersonalPeer}
			}
			return Decision{Allow: false, Reason: ReasonPersonalOnly}
		}

		// Rule 7: Personal <-> non-Personal: only a linked Narrator qualifies.
		if sender.Role == PersonalRole || recipient.Role == PersonalRole {
			p, other := sender, recipient
			pPlaced, otherPlaced := senderPlaced, recipientPlaced
			if recipient.Role == PersonalRole {
				p, other = recipient, sender
				pPlaced, otherPlaced = recipientPlaced, senderPlaced
			}
			if other.Role != NarratorRole {
				return Decision{Allow: false, Reason: ReasonPersonalOnly}
			}
			if !pPlaced || !otherPlaced {
				return Decision{Allow: false, Reason: ReasonUnplaced}
			}
			linked := slices.ContainsFunc(links, func(l Link) bool {
				if l.Epic != other.Session() {
					return false
				}
				hubMatch := l.Hub != "" && p.Hub == l.Hub
				sessMatch := l.Personal.Server != "" && l.Personal.SessionID != "" && l.Personal == p.Session()
				return hubMatch || sessMatch
			})
			if linked {
				return Decision{Allow: true, Reason: ReasonLinked}
			}
			return Decision{Allow: false, Reason: ReasonNotLinked}
		}

		// Rule 8: Non-Personal endpoints require a placed recipient.
		if !recipientPlaced {
			return Decision{Allow: false, Reason: ReasonUnplaced}
		}

		// Rule 9: Unplaced sender (outside Rex) reaches non-Narrator placed members only.
		if !senderPlaced {
			if recipient.Role == NarratorRole {
				return Decision{Allow: false, Reason: ReasonNarratorObserves}
			}
			return Decision{Allow: true, Reason: ReasonOutside}
		}

		// Rule 10: Cross-Epic isolation for placed non-Personal endpoints.
		if sender.Session() != recipient.Session() {
			return Decision{Allow: false, Reason: ReasonCrossEpic}
		}

		// Rule 11: Same-Epic Narrator inbound (system non-narrator mail only).
		if recipient.Role == NarratorRole {
			if op.System && sender.Role != NarratorRole {
				return Decision{Allow: true, Reason: ReasonSystem}
			}
			return Decision{Allow: false, Reason: ReasonNarratorObserves}
		}

		// Rule 12: Same-Epic Narrator outbound (OpControl with ControlRequestID to Orchestrator or Lead only).
		if sender.Role == NarratorRole {
			if recipient.Role == OrchestratorRole || recipient.Lead {
				if op.Kind == OpControl && op.ControlRequestID != "" {
					return Decision{Allow: true, Reason: ReasonControl}
				}
				return Decision{Allow: false, Reason: ReasonNarratorRoutine}
			}
			return Decision{Allow: false, Reason: ReasonNarratorWorker}
		}

		// Rule 13: Same-Epic non-Narrator, non-Personal peers.
		return Decision{Allow: true, Reason: ReasonSameEpic}
	}

	var checked int64

	// Focused exhaustive sweep over every (sender, recipient, opTemplate, linkSet) tuple.
	// To keep total runtime under 1s even with -race while still checking the full
	// Cartesian product of every discriminating attribute, we partition senders by
	// whether Hub is meaningful (Personal vs non-Personal, still testing a non-empty Hub
	// on non-Personal senders) and verify sender.Lead irrelevance in a dedicated subtest.
	var compactSenders []Endpoint
	for _, s := range senders {
		if s.Role != PersonalRole && s.Hub == hub2 {
			continue
		}
		compactSenders = append(compactSenders, s)
	}
	var compactRecipients []Endpoint
	for _, r := range recipients {
		if r.Role != PersonalRole && r.Hub == hub2 {
			continue
		}
		compactRecipients = append(compactRecipients, r)
	}

	for _, links := range linkSets {
		for _, s := range compactSenders {
			for _, r := range compactRecipients {
				for _, tmpl := range opTemplates {
					op := Operation{
						Kind:             tmpl.kind,
						ControlRequestID: tmpl.controlRequestID,
						System:           tmpl.system,
						Hub:              tmpl.hub,
						Unverified:       tmpl.unverified,
						Addressed:        makeAddressed(tmpl.addr, r),
					}
					got := CanExchange(s, r, op, links)
					want := specDecision(s, r, op, links)
					checked++

					if got != want {
						t.Fatalf("spec mismatch at case #%d:\n  sender=%+v\n  recipient=%+v\n  op=%+v (addressed=%+v)\n  links=%+v\n  got=%+v want=%+v",
							checked, s, r, op, op.Addressed, links, got, want)
					}

					// Direct universal security invariant assertions (independent of specDecision):

					// Property A: Addressed fence dominance.
					if tmpl.addr != addrNil && tmpl.addr != addrMatch {
						if got.Allow || got.Reason != ReasonFenced {
							t.Fatalf("Addressed fence violated: got=%+v for sender=%+v recipient=%+v op=%+v", got, s, r, op)
						}
						continue
					}

					// Property B: Unverified fail-closed for Personal and Narrator recipients.
					if op.Unverified && (r.Role == PersonalRole || r.Role == NarratorRole) {
						if got.Allow || got.Reason != ReasonUnverified {
							t.Fatalf("Unverified fail-closed violated: got=%+v for sender=%+v recipient=%+v op=%+v", got, s, r, op)
						}
						continue
					}

					// Property C: Cross-Epic isolation for distinct placed non-Personal endpoints.
					if s.Handle != r.Handle &&
						s.Role != PersonalRole && r.Role != PersonalRole &&
						s.Placed() && r.Placed() &&
						s.Session() != r.Session() {
						if got.Allow {
							t.Fatalf("Cross-Epic isolation violated: got=%+v for sender=%+v recipient=%+v op=%+v links=%+v", got, s, r, op, links)
						}
					}

					// Property D: Narrator outbound OpControl-only restriction inside its Epic.
					if s.Handle != r.Handle &&
						s.Role == NarratorRole &&
						r.Role != PersonalRole &&
						s.Placed() && r.Placed() {
						if got.Allow {
							if s.Session() != r.Session() ||
								op.Kind != OpControl ||
								op.ControlRequestID == "" ||
								(r.Role != OrchestratorRole && !r.Lead) ||
								r.Role == NarratorRole {
								t.Fatalf("Narrator OpControl-only restriction violated: got=%+v for sender=%+v recipient=%+v op=%+v", got, s, r, op)
							}
						}
					}

					// Property E: Same-Hub / same-session Personal peers never cross Hubs or use privileged op kinds.
					if s.Handle != r.Handle && s.Role == PersonalRole && r.Role == PersonalRole {
						if got.Allow {
							sameSess := s.Session() == r.Session()
							sameHub := s.Hub != "" && s.Hub == r.Hub
							if !s.Placed() || !r.Placed() ||
								op.System ||
								(op.Kind != OpSend && op.Kind != OpReply) ||
								(!sameSess && !sameHub) {
								t.Fatalf("Personal peer isolation violated: got=%+v for sender=%+v recipient=%+v op=%+v", got, s, r, op)
							}
						}
					}
				}
			}
		}
	}

	// Verify auxiliary invariants:
	// 1) ControlRequestID and op.Hub do not leak authority into unrelated OpKinds.
	// 2) sender.Lead has no effect on any decision.
	t.Run("auxiliary_invariance", func(t *testing.T) {
		probeSenders := []Endpoint{
			{Handle: "h1", Role: "", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: OrchestratorRole, Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: NarratorRole, Server: srv1, SessionID: sessA},
		}
		probeRecipients := []Endpoint{
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: NarratorRole, Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA, Lead: true},
			{Handle: "h2", Role: OrchestratorRole, Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub1},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub2},
			{Handle: "h2", Role: NarratorRole, Server: srv1, SessionID: sessA},
		}
		for _, links := range linkSets {
			for _, s := range probeSenders {
				sLead := s
				sLead.Lead = true
				for _, r := range probeRecipients {
					for _, kind := range opKinds {
						for _, sys := range []bool{false, true} {
							for _, unv := range []bool{false, true} {
								base := Operation{Kind: kind, System: sys, Unverified: unv}
								if kind == OpControl {
									base.ControlRequestID = "req-1"
								}
								if kind == OpOperatorRelay {
									base.Hub = hub1
								}
								dNoLead := CanExchange(s, r, base, links)
								dWithLead := CanExchange(sLead, r, base, links)
								if dNoLead != dWithLead {
									t.Fatalf("sender.Lead affected CanExchange: s=%+v r=%+v op=%+v noLead=%+v withLead=%+v", s, r, base, dNoLead, dWithLead)
								}
								// Irrelevant ControlRequestID / Hub fields must not alter non-Control / non-OperatorRelay decisions.
								if kind != OpControl {
									opWithReq := base
									opWithReq.ControlRequestID = "req-1"
									if got := CanExchange(s, r, opWithReq, links); got != dNoLead {
										t.Fatalf("ControlRequestID leaked into %s: got=%+v want=%+v", kind, got, dNoLead)
									}
								}
								if kind != OpOperatorRelay {
									opWithHub := base
									opWithHub.Hub = hub1
									if got := CanExchange(s, r, opWithHub, links); got != dNoLead {
										t.Fatalf("op.Hub leaked into %s: got=%+v want=%+v", kind, got, dNoLead)
									}
								}
							}
						}
					}
				}
			}
		}
	})

	t.Logf("exhaustively verified %d CanExchange combinations across %d link sets", checked, len(linkSets))
}
