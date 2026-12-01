package core

import "testing"

// Every role keeps the row it had as a Stealth flag: a narrator and a
// personal agent take no part in crew work, every other role (none, a crew
// role, a custom one) is an ordinary member, and the orchestrator is the one
// member agent retire does not close.
func TestRoleCapsRows(t *testing.T) {
	for _, role := range []string{"", OrchestratorRole, "implementer", "reviewer", "translator"} {
		c := RoleCaps(role)
		if !c.Crew() || !c.Listed || !c.Announced || !c.Supervised || !c.Unrest || !c.Summons || c.Mail != MailSession || !c.StartsPeers() {
			t.Errorf("%q: %+v", role, c)
		}
		if c.Retirable != (role != OrchestratorRole) {
			t.Errorf("%q retirable: %v", role, c.Retirable)
		}
	}
	for role, standing := range map[string]Standing{PersonalRole: StandPersonal, NarratorRole: StandObserver} {
		c := RoleCaps(role)
		if c.Standing != standing || c.Crew() || c.Listed || c.Announced || c.Supervised || c.Unrest || c.Retirable || c.Mail != MailNamed || c.StartsPeers() {
			t.Errorf("%q: %+v", role, c)
		}
	}
	if RoleCaps(PersonalRole).Summons || !RoleCaps(NarratorRole).Summons {
		t.Error("a personal agent summons nothing; a narrator's summon is not refused by its role")
	}
}

// Host facts derive from the placements of a session's live agents: a
// personal agent makes it a Hub's, a crew member an Epic's, and a narrator
// only keeps a personal agent from starting (AutoPersonal) and marks a mixed
// Hub as conflicting.
func TestSessionFactsFromStandings(t *testing.T) {
	with := func(roles ...string) SessionFacts {
		var f SessionFacts
		for _, r := range roles {
			f.Live.Add(RoleCaps(r).Standing)
		}
		return f
	}
	for name, c := range map[string]struct {
		f                   SessionFacts
		hub, epic, conflict bool
		autoPersonal        bool
	}{
		"empty":                 {f: with(), autoPersonal: true},
		"personal":              {f: with(PersonalRole), hub: true, autoPersonal: true},
		"worker":                {f: with("implementer"), epic: true},
		"narrator":              {f: with(NarratorRole)},
		"personal and narrator": {f: with(PersonalRole, NarratorRole), hub: true, conflict: true},
		"personal and worker":   {f: with(PersonalRole, ""), hub: true, epic: true, conflict: true},
		"hub policy":            {f: SessionFacts{Policy: HostHub}, hub: true, autoPersonal: true},
		"epic policy":           {f: SessionFacts{Policy: HostEpic}, epic: true},
		"hub policy, crew":      {f: SessionFacts{Policy: HostHub, Crew: true}, hub: true, epic: true, conflict: true},
	} {
		if c.f.Hub() != c.hub || c.f.Epic() != c.epic || c.f.Conflict() != c.conflict || AutoPersonal(c.f, false, false, false, true) != c.autoPersonal {
			t.Errorf("%s: hub %v epic %v conflict %v auto %v", name, c.f.Hub(), c.f.Epic(), c.f.Conflict(), AutoPersonal(c.f, false, false, false, true))
		}
	}
}
