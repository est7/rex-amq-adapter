package core

import "testing"

// Every role keeps the row it had: a personal agent takes no part in crew
// work, and every other role (none, a crew role, a custom one) is an
// ordinary member. Whether an agent leads its Epic is the session's fact
// (the lead rule), not its role's: agent retire refuses a lead by that.
func TestRoleCapsRows(t *testing.T) {
	for _, role := range []string{"", "implementer", "architect", "reviewer", "translator"} {
		c := RoleCaps(role)
		if !c.Crew() || !c.Listed || !c.Announced || !c.Supervised || !c.Unrest || !c.Summons || !c.Retirable || c.Mail != MailSession || !c.StartsPeers() {
			t.Errorf("%q: %+v", role, c)
		}
	}
	c := RoleCaps(PersonalRole)
	if c.Standing != StandPersonal || c.Crew() || c.Listed || c.Announced || c.Supervised || c.Unrest || c.Retirable || c.Summons || c.Mail != MailNamed || c.StartsPeers() {
		t.Errorf("personal: %+v", c)
	}
}

// Host facts derive from the placements of a session's live agents: a
// personal agent makes it a Hub's and a crew member an Epic's.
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
		"empty":               {f: with(), autoPersonal: true},
		"personal":            {f: with(PersonalRole), hub: true, autoPersonal: true},
		"worker":              {f: with("implementer"), epic: true},
		"personal and worker": {f: with(PersonalRole, ""), hub: true, epic: true, conflict: true},
		"hub policy":          {f: SessionFacts{Policy: HostHub}, hub: true, autoPersonal: true},
		"epic policy":         {f: SessionFacts{Policy: HostEpic}, epic: true},
		"hub policy, crew":    {f: SessionFacts{Policy: HostHub, Crew: true}, hub: true, epic: true, conflict: true},
	} {
		if c.f.Hub() != c.hub || c.f.Epic() != c.epic || c.f.Conflict() != c.conflict || AutoPersonal(c.f, false, false, false, true) != c.autoPersonal {
			t.Errorf("%s: hub %v epic %v conflict %v auto %v", name, c.f.Hub(), c.f.Epic(), c.f.Conflict(), AutoPersonal(c.f, false, false, false, true))
		}
	}
}
