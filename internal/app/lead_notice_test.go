package app

import (
	"context"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/crew"
)

// startAs starts a Pi agent in b with pane label label.
func startAs(t *testing.T, e Env, term *fakeTerm, b, session, label string) (core.Handle, string) {
	t.Helper()
	term.mu.Lock()
	term.label = label
	term.mu.Unlock()
	return startPi(t, e, b, session)
}

const standsIn = "coordinates this session"

// leadWorld is a Rex session recorded as an Epic of no crew, led by the
// first implementer to arrive.
func leadWorld(t *testing.T, term *fakeTerm) Env {
	t.Helper()
	e := realAmqEnv(t, term)
	if err := e.Store.PutSessionPolicy(epicPolicy("session:s", fakeServer, "", "claude-90", e.Now())); err != nil {
		t.Fatal(err)
	}
	return e
}

// In an Epic, every agent but its lead is told at start that what its texts
// would take to the human goes to the lead; the lead itself is not told to
// ask itself.
func TestPeersOfALeadAreToldItStandsInForTheHuman(t *testing.T) {
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:a": "window:1", "block:b": "window:1"}}
	e := leadWorld(t, term)
	lead, n := startAs(t, e, term, "block:a", "s1", implementerRole)
	if strings.Contains(n, standsIn) {
		t.Fatalf("the lead was told to defer to a lead:\n%s", n)
	}
	_, n = startAs(t, e, term, "block:b", "s2", "reviewer")
	if !strings.Contains(n, standsIn) || !strings.Contains(n, "send it to "+string(lead)+" instead") || !strings.Contains(n, "AGENTS.md") {
		t.Fatalf("a peer of %s was not told it stands in for the human:\n%s", lead, n)
	}
}

// Without a lead the user is present, and nobody is told otherwise.
func TestWithoutALeadTheHumanIsTheHuman(t *testing.T) {
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:a": "window:1", "block:b": "window:1"}}
	e := realAmqEnv(t, term)
	startAs(t, e, term, "block:a", "s1", "implementer")
	if _, n := startAs(t, e, term, "block:b", "s2", "reviewer"); strings.Contains(n, standsIn) {
		t.Fatalf("a session without a lead got its notice:\n%s", n)
	}
}

// A lead that arrives after its peers tells them at their next prompt.
func TestALateLeadIsAnnouncedAsTheHumansStandIn(t *testing.T) {
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:a": "window:1", "block:b": "window:1"}}
	e := leadWorld(t, term)
	startAs(t, e, term, "block:a", "s1", "reviewer")
	late, _ := startAs(t, e, term, "block:b", "s2", implementerRole)
	if s := notice(t, e, EventPrompt, core.Pi, "block:a", "s1"); !strings.Contains(s, string(late)+" (pi, implementer) joined") || !strings.Contains(s, "send it to "+string(late)+" instead") {
		t.Fatalf("the reviewer was not told %s stands in for the human: %q", late, s)
	}
}

// An agent that takes a role with join hears of the lead beside it in the
// briefing join prints; one that becomes the lead with join tells its mates
// at their next prompt.
func TestJoinCarriesTheLeadsStandIn(t *testing.T) {
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:a": "window:1", "block:b": "window:1"}, tabs: map[string]string{"window:1": "Window 1"}}
	e := leadWorld(t, term)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lead, _ := startAs(t, e, term, "block:a", "s1", implementerRole)
	startAs(t, e, term, "block:b", "s2", "")
	j, err := e.Join(context.Background(), Location{Block: "block:b"}, "", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(j.Briefing, "send it to "+string(lead)+" instead") {
		t.Fatalf("join's briefing lacks the stand-in:\n%s", j.Briefing)
	}

	term2 := &fakeTerm{state: "idle", windows: map[string]string{"block:c": "window:1", "block:d": "window:1"}, tabs: map[string]string{"window:1": "Window 1"}}
	e2 := leadWorld(t, term2)
	e2.Crews = e.Crews
	startAs(t, e2, term2, "block:c", "s3", "reviewer")
	h, _ := startAs(t, e2, term2, "block:d", "s4", "")
	_ = notice(t, e2, EventPrompt, core.Pi, "block:c", "s3") // h's arrival
	if _, err := e2.Join(context.Background(), Location{Block: "block:d"}, "", implementerRole); err != nil {
		t.Fatal(err)
	}
	if s := notice(t, e2, EventPrompt, core.Pi, "block:c", "s3"); !strings.Contains(s, "send it to "+string(h)+" instead") {
		t.Fatalf("the reviewer did not hear that %s became the lead: %q", h, s)
	}
}
