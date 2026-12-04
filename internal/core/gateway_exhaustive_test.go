package core

import (
	"slices"
	"testing"
)

// TestCanExchangeExhaustive exhaustively verifies core.CanExchange across a
// finite equivalence-class domain of endpoints, operations, Addressed fences
// (including historical non-fence metadata drift), and link sets using
// independent declarative policy obligations (negative safety invariants and
// positive permission obligations) plus focused precedence tables for boundary
// reason codes.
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
		{"", ""},      // completely unplaced
		{srv1, ""},    // server only (still unplaced)
		{"", sessA},   // session only (still unplaced)
		{srv1, sessA}, // placed on srv1 / sessA
		{srv1, sessB}, // placed on srv1 / sessB
		{srv2, sessA}, // placed on srv2 / sessA (same session id, different server)
	}

	roles := []string{
		"",
		"implementer",
		"reviewer",
		PersonalRole,
		ConsultantRole,
	}

	hubs := []HubKey{"", hub1, hub2}

	opKinds := []OpKind{
		OpSend,
		OpReply,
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

	// Build finite representative sender and recipient universes.
	// CanExchange inspects sender.Handle only via equality with recipient.Handle,
	// so fixing sender.Handle="h1" and varying recipient.Handle over {"h1","h2"}
	// covers both self and distinct-handle equivalence classes without loss.
	var senders []Endpoint
	for _, role := range roles {
		for _, p := range placements {
			for _, h := range hubs {
				if role != PersonalRole && role != ConsultantRole && h == hub2 {
					continue
				}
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
						if role != PersonalRole && role != ConsultantRole && h == hub2 {
							continue
						}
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

	type baseOpSpec struct {
		kind             OpKind
		controlRequestID string
		system           bool
		hub              HubKey
		unverified       bool
	}
	var baseOps []baseOpSpec
	for _, kind := range opKinds {
		reqIDs := []string{"", "req-1"}
		opHubs := []HubKey{""}
		if kind == OpOperatorRelay {
			opHubs = []HubKey{"", hub1, hub2}
		}
		for _, reqID := range reqIDs {
			for _, sys := range []bool{false, true} {
				for _, oh := range opHubs {
					for _, unv := range []bool{false, true} {
						baseOps = append(baseOps, baseOpSpec{
							kind:             kind,
							controlRequestID: reqID,
							system:           sys,
							hub:              oh,
							unverified:       unv,
						})
					}
				}
			}
		}
	}

	// Build Addressed snapshots whose placement fence matches recipient while
	// non-fence historical metadata (Handle, Role, Lead, Hub) differs, reflecting
	// real provenance records stored before an in-place role/lead/Hub change.
	driftedAddressed := func(r Endpoint) Endpoint {
		otherRole := "implementer"
		if r.Role == "implementer" {
			otherRole = "implementer"
		}
		otherHub := hub1
		if r.Hub == hub1 {
			otherHub = hub2
		}
		otherHandle := Handle("stale-handle")
		if r.Handle == otherHandle {
			otherHandle = "other-handle"
		}
		return Endpoint{
			Handle:     otherHandle,
			Role:       otherRole,
			Server:     r.Server,
			SessionID:  r.SessionID,
			Generation: r.Generation,
			Lead:       !r.Lead,
			Hub:        otherHub,
		}
	}

	mismatchAddressed := func(r Endpoint) [3]Endpoint {
		badSrv := r
		if badSrv.Server == srv1 {
			badSrv.Server = srv2
		} else {
			badSrv.Server = srv1
		}
		badSess := r
		if badSess.SessionID == sessA {
			badSess.SessionID = sessB
		} else {
			badSess.SessionID = sessA
		}
		badGen := r
		badGen.Generation = r.Generation + 1
		return [3]Endpoint{badSrv, badSess, badGen}
	}

	hasHubEpicLink := func(links []Link, epic SessionKey, hub HubKey) bool {
		return hub != "" && slices.ContainsFunc(links, func(l Link) bool {
			return l.Epic == epic && l.Hub == hub
		})
	}

	var checked int64

	for _, links := range linkSets {
		for _, s := range senders {
			sPlaced := s.Server != "" && s.SessionID != ""
			for _, r := range recipients {
				rPlaced := r.Server != "" && r.SessionID != ""
				exactAddr := r
				driftedAddr := driftedAddressed(r)
				mismatches := mismatchAddressed(r)

				for _, spec := range baseOps {
					baseOp := Operation{
						Kind:             spec.kind,
						ControlRequestID: spec.controlRequestID,
						System:           spec.system,
						Hub:              spec.hub,
						Unverified:       spec.unverified,
					}
					got := CanExchange(s, r, baseOp, links)
					checked++

					// Obligation 1: Addressed fence dominance and placement-only sensitivity.
					// Any Server, SessionID, or Generation mismatch must deny with ReasonFenced
					// regardless of Unverified, System, OpKind, Self, or Links.
					for _, bad := range mismatches {
						opFenced := baseOp
						b := bad
						opFenced.Addressed = &b
						d := CanExchange(s, r, opFenced, links)
						checked++
						if d.Allow || d.Reason != ReasonFenced {
							t.Fatalf("Addressed fence dominance violated: got=%+v for s=%+v r=%+v op=%+v addr=%+v", d, s, r, opFenced, b)
						}
					}
					// Matching (Server, SessionID, Generation) must preserve the live policy
					// decision both when exact and when historical Handle/Role/Lead/Hub drifted.
					for _, okAddr := range []Endpoint{exactAddr, driftedAddr} {
						opMatched := baseOp
						a := okAddr
						opMatched.Addressed = &a
						d := CanExchange(s, r, opMatched, links)
						checked++
						if d != got {
							t.Fatalf("Addressed non-fence metadata changed decision: base=%+v matched=%+v for s=%+v r=%+v addr=%+v op=%+v",
								got, d, s, r, a, baseOp)
						}
					}

					// Obligation 2: Unverified fail-closed for Stealth (Personal and
					// Consultant) recipients; Unverified must not alter decisions for
					// non-Stealth recipients.
					if baseOp.Unverified {
						if r.Role == PersonalRole || r.Role == ConsultantRole {
							if got.Allow || got.Reason != ReasonUnverified {
								t.Fatalf("Unverified fail-closed violated: got=%+v for s=%+v r=%+v op=%+v", got, s, r, baseOp)
							}
							continue
						}
						verifiedOp := baseOp
						verifiedOp.Unverified = false
						if v := CanExchange(s, r, verifiedOp, links); got != v {
							t.Fatalf("Unverified altered non-Stealth decision: unverified=%+v verified=%+v for s=%+v r=%+v op=%+v",
								got, v, s, r, baseOp)
						}
					}

					// Obligation 3: Consultant isolation and Personal <-> Consultant channel.
					// Checked before OpNotify, OpOperatorRelay, self, and all generic rules:
					// a consultant exchanges only verified, non-system OpSend/OpReply with a
					// placed Personal agent in the same session or same nonempty Hub, never
					// with itself, another consultant, an Epic member, or via links.
					if s.Role == ConsultantRole || r.Role == ConsultantRole {
						otherIsPersonal := (s.Role == ConsultantRole && r.Role == PersonalRole) ||
							(r.Role == ConsultantRole && s.Role == PersonalRole)
						ordinary := (baseOp.Kind == OpSend || baseOp.Kind == OpReply) && !baseOp.System
						sameScope := s.Session() == r.Session() || (s.Hub != "" && s.Hub == r.Hub)
						wantAllow := otherIsPersonal && ordinary && sPlaced && rPlaced && sameScope
						wantReason := ReasonConsultIsolated
						if wantAllow {
							wantReason = ReasonPersonalConsult
						} else if otherIsPersonal && ordinary && (!sPlaced || !rPlaced) {
							wantReason = ReasonUnplaced
						}
						if got.Allow != wantAllow || got.Reason != wantReason {
							t.Fatalf("Consultant policy violated: got=%+v wantAllow=%v wantReason=%s for s=%+v r=%+v op=%+v links=%+v",
								got, wantAllow, wantReason, s, r, baseOp, links)
						}
						continue
					}

					// Obligation 4: OpOperatorRelay is dedicated to system self-mail to the
					// placed lead of a Hub-linked Epic and never falls through to self or
					// generic rules.
					if baseOp.Kind == OpOperatorRelay {
						wantAllow := baseOp.System && s.Handle == r.Handle && r.Lead &&
							rPlaced && hasHubEpicLink(links, r.Session(), baseOp.Hub)
						if got.Allow != wantAllow {
							t.Fatalf("OpOperatorRelay policy violated: got=%+v wantAllow=%v for s=%+v r=%+v op=%+v links=%+v",
								got, wantAllow, s, r, baseOp, links)
						}
						if wantAllow && got.Reason != ReasonOperatorRelay {
							t.Fatalf("OpOperatorRelay allowed with wrong reason: got=%+v", got)
						}
						if !wantAllow && got.Reason != ReasonRelayNotLinked {
							t.Fatalf("OpOperatorRelay denied with wrong reason: got=%+v", got)
						}
						continue
					}

					// Obligation 5: System OpNotify to a Personal agent in its own name, and
					// positive self-delivery obligation for all other non-relay self ops
					// (Consultant self-mail was already denied in Obligation 3).
					if s.Handle == r.Handle {
						if baseOp.Kind == OpNotify && baseOp.System && r.Role == PersonalRole {
							if got.Allow != rPlaced {
								t.Fatalf("OpNotify placement rule violated: got=%+v rPlaced=%v for r=%+v", got, rPlaced, r)
							}
							if rPlaced && got.Reason != ReasonNotify {
								t.Fatalf("OpNotify allowed with wrong reason: got=%+v", got)
							}
							if !rPlaced && got.Reason != ReasonUnplaced {
								t.Fatalf("OpNotify unplaced denied with wrong reason: got=%+v", got)
							}
						} else if !got.Allow || got.Reason != ReasonSelf {
							t.Fatalf("Self-delivery positive obligation violated: got=%+v for s=%+v r=%+v op=%+v", got, s, r, baseOp)
						}
						continue
					}

					// Obligation 6: Personal <-> Personal peers (both positive and negative).
					if s.Role == PersonalRole && r.Role == PersonalRole {
						ordinary := (baseOp.Kind == OpSend || baseOp.Kind == OpReply) && !baseOp.System
						sameScope := s.Session() == r.Session() || (s.Hub != "" && s.Hub == r.Hub)
						wantAllow := ordinary && sPlaced && rPlaced && sameScope
						if got.Allow != wantAllow {
							t.Fatalf("Personal peer policy violated: got=%+v wantAllow=%v for s=%+v r=%+v op=%+v",
								got, wantAllow, s, r, baseOp)
						}
						if wantAllow && got.Reason != ReasonPersonalPeer {
							t.Fatalf("Personal peer allowed with wrong reason: got=%+v", got)
						}
						continue
					}

					// Obligation 7: a Personal agent mails no Epic member, linked or not
					// (Consultant was handled in Obligation 3): what an Epic tells the
					// user goes through the Hub's inbox.
					if s.Role == PersonalRole || r.Role == PersonalRole {
						if got.Allow || got.Reason != ReasonPersonalOnly {
							t.Fatalf("Personal/member isolation violated: got=%+v for s=%+v r=%+v op=%+v links=%+v",
								got, s, r, baseOp, links)
						}
						continue
					}

					// Obligation 8: Non-Personal, non-Consultant recipient must be placed.
					if !rPlaced {
						if got.Allow || got.Reason != ReasonUnplaced {
							t.Fatalf("Unplaced recipient rule violated: got=%+v for s=%+v r=%+v op=%+v", got, s, r, baseOp)
						}
						continue
					}

					// Obligation 9: Outside (unplaced) sender reaches placed members
					// (Personal and Consultant were handled in Obligations 3, 6, and 7).
					if !sPlaced {
						if !got.Allow || got.Reason != ReasonOutside {
							t.Fatalf("Outside sender rule violated: got=%+v for s=%+v r=%+v", got, s, r)
						}
						continue
					}

					// Obligation 10: Cross-Epic isolation for placed non-Personal, non-Consultant peers.
					if s.Session() != r.Session() {
						if got.Allow || got.Reason != ReasonCrossEpic {
							t.Fatalf("Cross-Epic isolation violated: got=%+v for s=%+v r=%+v op=%+v links=%+v",
								got, s, r, baseOp, links)
						}
						continue
					}

					// Obligation 11: Same-Epic ordinary peers positive obligation.
					if !got.Allow || got.Reason != ReasonSameEpic {
						t.Fatalf("Same-Epic peer positive obligation violated: got=%+v for s=%+v r=%+v op=%+v", got, s, r, baseOp)
					}
				}
			}
		}
	}

	// Focused boundary table pinning exact denial/allow reasons where multiple rules overlap.
	t.Run("exact_reason_precedence_table", func(t *testing.T) {
		p1 := Endpoint{Handle: "p1", Role: PersonalRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}
		p2SameHub := Endpoint{Handle: "p2", Role: PersonalRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub1}
		p2OtherHub := Endpoint{Handle: "p2", Role: PersonalRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub2}
		pUnplaced := Endpoint{Handle: "p2", Role: PersonalRole, Generation: 1, Hub: hub1}
		c1 := Endpoint{Handle: "c1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}
		c2SameHub := Endpoint{Handle: "c2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub1}
		cUnplaced := Endpoint{Handle: "c2", Role: ConsultantRole, Generation: 1, Hub: hub1}
		leadA := Endpoint{Handle: "o1", Role: "implementer", Server: srv1, SessionID: sessA, Generation: 1, Lead: true}
		workerA := Endpoint{Handle: "w1", Role: "implementer", Server: srv1, SessionID: sessA, Generation: 1}

		priorGen := p1
		priorGen.Generation = 0
		priorGenC1 := c1
		priorGenC1.Generation = 0
		driftedLeadAddr := Endpoint{Handle: "o1", Role: "reviewer", Server: srv1, SessionID: sessA, Generation: 1, Lead: false}
		driftedPeerAddr := Endpoint{Handle: "p2", Role: "", Server: srv1, SessionID: sessB, Generation: 1, Hub: ""}
		driftedConsultAddr := Endpoint{Handle: "c2", Role: "", Server: srv1, SessionID: sessB, Generation: 1, Hub: ""}
		driftedFromConsultAddr := Endpoint{Handle: "o1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}

		hubLink := []Link{{Hub: hub1, Epic: leadA.Session()}}

		for _, tc := range []struct {
			name   string
			from   Endpoint
			to     Endpoint
			op     Operation
			links  []Link
			allow  bool
			reason string
		}{
			{
				name:   "fenced beats unverified and notify and self",
				from:   p1,
				to:     p1,
				op:     Operation{Kind: OpNotify, System: true, Unverified: true, Addressed: &priorGen},
				links:  hubLink,
				allow:  false,
				reason: ReasonFenced,
			},
			{
				name:   "operator relay reaches the lead of the linked Epic",
				from:   leadA,
				to:     leadA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub1},
				links:  hubLink,
				allow:  true,
				reason: ReasonOperatorRelay,
			},
			{
				name:   "operator relay refuses a member that does not lead",
				from:   workerA,
				to:     workerA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub1},
				links:  hubLink,
				allow:  false,
				reason: ReasonRelayNotLinked,
			},
			{
				name:   "operator relay refuses a lead linked to another Hub",
				from:   leadA,
				to:     leadA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub2},
				links:  hubLink,
				allow:  false,
				reason: ReasonRelayNotLinked,
			},
			{
				name:   "unverified beats personal peer same hub",
				from:   p1,
				to:     p2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "personal peer privileged system send denied as personal_only before placement",
				from:   p1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend, System: true},
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "personal peer ordinary send to unplaced denied as unplaced",
				from:   p1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "personal peer across different hubs denied as personal_only",
				from:   p1,
				to:     p2OtherHub,
				op:     Operation{Kind: OpReply},
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "personal to the lead of a linked Epic denied as personal_only",
				from:   p1,
				to:     leadA,
				op:     Operation{Kind: OpSend},
				links:  hubLink,
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "linked lead to personal denied as personal_only",
				from:   leadA,
				to:     p1,
				op:     Operation{Kind: OpSend},
				links:  hubLink,
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "drifted historical role and lead in Addressed still allow a same-Epic send to the lead",
				from:   workerA,
				to:     leadA,
				op:     Operation{Kind: OpSend, Addressed: &driftedLeadAddr},
				allow:  true,
				reason: ReasonSameEpic,
			},
			{
				name:   "drifted historical role/hub in Addressed still allows same-Hub personal peer",
				from:   p1,
				to:     p2SameHub,
				op:     Operation{Kind: OpSend, Addressed: &driftedPeerAddr},
				allow:  true,
				reason: ReasonPersonalPeer,
			},
			{
				name:   "fenced beats unverified and consultant isolation",
				from:   c1,
				to:     c1,
				op:     Operation{Kind: OpSend, Unverified: true, Addressed: &priorGenC1},
				allow:  false,
				reason: ReasonFenced,
			},
			{
				name:   "unverified beats same-hub personal consult",
				from:   p1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "unverified beats consultant-to-consultant isolation",
				from:   c1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "consultant beats operator relay and self",
				from:   c1,
				to:     c1,
				op:     Operation{Kind: OpOperatorRelay, System: true, Hub: hub1},
				links:  hubLink,
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "consultant privileged system send denied as isolated before placement",
				from:   p1,
				to:     cUnplaced,
				op:     Operation{Kind: OpSend, System: true},
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "consultant ordinary send to unplaced personal denied as unplaced",
				from:   c1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "personal ordinary send to unplaced consultant denied as unplaced",
				from:   p1,
				to:     cUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "consultant same-hub personal reply allowed across sessions",
				from:   c1,
				to:     p2SameHub,
				op:     Operation{Kind: OpReply},
				allow:  true,
				reason: ReasonPersonalConsult,
			},
			{
				name:   "consultant different-hub personal send denied as isolated",
				from:   c1,
				to:     p2OtherHub,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "drifted historical role/hub in Addressed still allows same-Hub personal consult",
				from:   p1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Addressed: &driftedConsultAddr},
				allow:  true,
				reason: ReasonPersonalConsult,
			},
			{
				name:   "drifted historical consultant role in Addressed still allows live same-Epic peer",
				from:   workerA,
				to:     leadA,
				op:     Operation{Kind: OpSend, Addressed: &driftedFromConsultAddr},
				allow:  true,
				reason: ReasonSameEpic,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := CanExchange(tc.from, tc.to, tc.op, tc.links)
				if got.Allow != tc.allow || got.Reason != tc.reason {
					t.Fatalf("CanExchange = %+v, want allow=%v reason=%s", got, tc.allow, tc.reason)
				}
			})
		}
	})

	// Auxiliary irrelevance invariants: sender.Lead, ControlRequestID, and op.Hub
	// outside OpOperatorRelay must never change any gateway decision.
	t.Run("auxiliary_invariance", func(t *testing.T) {
		probeSenders := []Endpoint{
			{Handle: "h1", Role: "", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Hub: hub1},
		}
		probeRecipients := []Endpoint{
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA, Lead: true},
			{Handle: "h1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA, Lead: true},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub1},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub2},
			{Handle: "h2", Role: "reviewer", Server: srv1, SessionID: sessB},
			{Handle: "h2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Hub: hub1},
			{Handle: "h2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Hub: hub2},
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
								if kind == OpOperatorRelay {
									base.Hub = hub1
								}
								dNoLead := CanExchange(s, r, base, links)
								if dWithLead := CanExchange(sLead, r, base, links); dNoLead != dWithLead {
									t.Fatalf("sender.Lead affected CanExchange: s=%+v r=%+v op=%+v noLead=%+v withLead=%+v", s, r, base, dNoLead, dWithLead)
								}
								opWithReq := base
								opWithReq.ControlRequestID = "req-1"
								if got := CanExchange(s, r, opWithReq, links); got != dNoLead {
									t.Fatalf("ControlRequestID leaked into %s: got=%+v want=%+v", kind, got, dNoLead)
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

	t.Logf("exhaustively verified %d CanExchange evaluations across %d link sets (including drifted Addressed metadata)", checked, len(linkSets))
}
