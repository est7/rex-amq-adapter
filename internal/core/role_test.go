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
// personal agent makes it a Hub's and a crew member an Epic's, while a plain
// agent (RoleNone) makes it neither and still keeps a personal agent out.
// What an unlabelled agent in a Hub directory intends (personal) depends on
// the session's policy and crew only; its live agents decide admission.
func TestSessionFactsFromStandings(t *testing.T) {
	with := func(roles ...string) SessionFacts {
		var f SessionFacts
		for _, r := range roles {
			f.Count(r)
		}
		return f
	}
	for name, c := range map[string]struct {
		f                   SessionFacts
		hub, epic, conflict bool
		intendsPersonal     bool
		admitPersonal       string
	}{
		"empty":               {f: with(), intendsPersonal: true},
		"personal":            {f: with(PersonalRole), hub: true, intendsPersonal: true},
		"worker":              {f: with("implementer"), epic: true, intendsPersonal: true, admitPersonal: ReasonNoPersonal},
		"plain":               {f: with(RoleNone), intendsPersonal: true, admitPersonal: ReasonPlainSession},
		"personal and worker": {f: with(PersonalRole, "implementer"), hub: true, epic: true, conflict: true, intendsPersonal: true, admitPersonal: ReasonNoPersonal},
		"personal and plain":  {f: with(PersonalRole, RoleNone), hub: true, conflict: true, intendsPersonal: true, admitPersonal: ReasonPlainSession},
		"hub policy":          {f: SessionFacts{Policy: HostHub}, hub: true, intendsPersonal: true},
		"epic policy":         {f: SessionFacts{Policy: HostEpic}, epic: true, admitPersonal: ReasonNoPersonal},
		"hub policy, crew":    {f: SessionFacts{Policy: HostHub, Crew: true}, hub: true, epic: true, conflict: true, admitPersonal: ReasonNoPersonal},
	} {
		intends := IntendedRole(c.f, RoleNone, false, false, true) == PersonalRole
		admit := AdmitRole(c.f, "", PersonalRole)
		if c.f.Hub() != c.hub || c.f.Epic() != c.epic || c.f.Conflict() != c.conflict || intends != c.intendsPersonal || admit != c.admitPersonal {
			t.Errorf("%s: hub %v epic %v conflict %v intends personal %v admit personal %q", name, c.f.Hub(), c.f.Epic(), c.f.Conflict(), intends, admit)
		}
	}
}
