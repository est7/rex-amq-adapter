package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/app"
	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// epic show declares FieldModel: app.SessionView{} so unknown --fields names
// are rejected pre-I/O with exit 2 (invalid_input) without invoking Rex/amq
// or creating the state directory, while OperatorGuard still refuses
// unattended callers first.
func TestEpicShowFieldsRejectsUnknownPreIO(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_AMQ_REX", stub)
	t.Setenv("REX_AMQ_AMQ", stub)
	state := filepath.Join(t.TempDir(), "state-never-made")
	t.Setenv("REX_AMQ_ADAPTER_HOME", state)

	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	for _, tc := range []struct {
		name     string
		args     []string
		badField string
	}{
		{"no_session_unknown", []string{"epic", "show", "--fields", "nonesuch"}, "nonesuch"},
		{"with_session_unknown", []string{"epic", "show", s, "--fields", "lifecycle,nonesuch"}, "nonesuch"},
		{"optional_and_typo", []string{"epic", "show", s, "--fields", "hand_back,goal_pth"}, "goal_pth"},
	} {
		code, env := machine(t, tc.args...)
		if code != 2 || env.code() != "invalid_input" {
			t.Errorf("%s: exit %d %q (%+v), want 2 invalid_input", tc.name, code, env.code(), env.Error)
			continue
		}
		if env.Error == nil || env.Error.Details["field"] != tc.badField {
			t.Errorf("%s: error details %+v, want field=%q", tc.name, env.Error, tc.badField)
		}
		avail, _ := env.Error.Details["available"].([]any)
		var gotAvail []string
		for _, a := range avail {
			if str, ok := a.(string); ok {
				gotAvail = append(gotAvail, str)
			}
		}
		for _, wantField := range []string{"lifecycle", "obligations", "hand_back", "progress", "narrative", "goal_path", "grant_path"} {
			if !slices.Contains(gotAvail, wantField) {
				t.Errorf("%s: available %v missing %q", tc.name, gotAvail, wantField)
			}
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a rejected epic show --fields invoked rex or amq")
	}
	if _, err := os.Stat(state); err == nil {
		t.Errorf("a rejected epic show --fields created state dir %s", state)
	}

	// OperatorGuard still runs before --fields validation.
	t.Setenv("ME_UNATTENDED", "1")
	check(t, []want{{[]string{"epic", "show", s, "--fields", "nonesuch"}, 6, "guard_denied"}})
}

// epic show --fields accepts every declared app.SessionView field even when
// omitempty omits nil/empty values (hand_back, progress, narrative, lifecycle,
// goal_path, grant_path), across both the cockpit path (with view.json and
// before the first narrator refresh) and the in-pane ReadSessionView path,
// without fabricating omitted fields.
func TestEpicShowFieldsOmittedAndPopulated(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_AMQ_REX", stub)
	t.Setenv("REX_AMQ_AMQ", stub)

	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: os.Getenv("REX_AMQ_ADAPTER_HOME")}}
	srv := "unix:///t.sock"
	hubKey := core.NewHubKey(srv, hub)
	now := time.Now().UTC().Truncate(time.Second)

	sViewSparse := "session:01a1eac4-f222-7d79-9291-9a8a86d39f01"
	sViewFull := "session:01a1eac4-f222-7d79-9291-9a8a86d39f02"
	sNoViewGrant := "session:01a1eac4-f222-7d79-9291-9a8a86d39f03"
	sNoViewBare := "session:01a1eac4-f222-7d79-9291-9a8a86d39f04"
	sNoLifecycle := "session:01a1eac4-f222-7d79-9291-9a8a86d39f05"

	for _, sid := range []string{sViewSparse, sViewFull, sNoViewGrant, sNoViewBare} {
		if err := s.PutLink(core.Link{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sid}}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: sid, Server: srv, Hub: hubKey, Name: "epic-" + sid[len(sid)-4:], Dir: "/repo",
			State: store.EpicOpened, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Sparse view.json: hand_back, progress, narrative, goal_path, grant_path all nil/empty.
	if err := s.PutView(sViewSparse, app.SessionView{
		Schema:       app.ViewSchema,
		Session:      app.ViewSession{Server: srv, SessionID: sViewSparse, Epic: "epic-9f01"},
		Narrator:     "agy-11",
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"adapter records"},
	}); err != nil {
		t.Fatal(err)
	}

	// Full view.json with narrative, progress, hand_back, and grant.
	pct := 50
	if err := s.PutView(sViewFull, app.SessionView{
		Schema:    app.ViewSchema,
		Session:   app.ViewSession{Server: srv, SessionID: sViewFull, Epic: "epic-9f02"},
		Narrator:  "agy-12",
		Narrative: &app.ViewNarrative{Text: "S1 in review", At: now},
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Fix", Stage: store.StageImplementing}},
			TotalSlices:  1,
			Counts:       store.StageCounts{Implementing: 1},
			Percent:      &pct,
			Revision:     1,
			UpdatedAt:    now,
		},
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"adapter records"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutHandBack(sViewFull, store.HandBack{By: "agy-02", At: now, Body: "## Review queue\nOK", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutGrant(store.Grant{
		SessionID: sViewFull, RelayedBy: "agy-01", RelayedAt: now,
		Contract: "/me/epics/full.md", ContractSHA256: "deadbeef",
	}); err != nil {
		t.Fatal(err)
	}

	// No view.json yet, but lifecycle + grant exist.
	if _, err := s.PutGrant(store.Grant{
		SessionID: sNoViewGrant, RelayedBy: "agy-01", RelayedAt: now,
		Contract: "/me/epics/pre-refresh.md", ContractSHA256: "cafebabe",
	}); err != nil {
		t.Fatal(err)
	}

	// Session with view.json and no lifecycle.json at all (plain session read by narrator).
	if err := s.PutView(sNoLifecycle, app.SessionView{
		Schema:       app.ViewSchema,
		Session:      app.ViewSession{Server: srv, SessionID: sNoLifecycle},
		Narrator:     "agy-15",
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"adapter records"},
	}); err != nil {
		t.Fatal(err)
	}

	// Register live agents for the in-pane ReadSessionView paths.
	for _, a := range []testAgent{
		{Handle: "agy-11", Kind: core.Agy, Role: core.NarratorRole, Server: srv, BlockID: "block:narr-sparse", SessionID: sViewSparse, WindowID: "window:1", AgentPID: 999991},
		{Handle: "agy-15", Kind: core.Agy, Role: core.NarratorRole, Server: srv, BlockID: "block:narr-nolc", SessionID: sNoLifecycle, WindowID: "window:2", AgentPID: 999992},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-1", Server: srv, HubKey: hubKey}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIdentity(store.Identity{Handle: "pi-05", Kind: core.Pi, Role: core.PersonalRole, Cwd: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireLease(store.Lease{
		Handle:      "pi-05",
		Place:       store.Place{Server: srv, SessionID: "session:hub-1", WindowID: "window:3", BlockID: "block:personal"},
		Incarnation: store.Incarnation{PID: 999993},
		AcquiredAt:  now,
	}, now); err != nil {
		t.Fatal(err)
	}

	allOptional := "lifecycle,obligations,hand_back,progress,narrative,goal_path,grant_path"
	onlyOmitted := "hand_back,progress,narrative,goal_path,grant_path"

	// 1. Cockpit path with view.json and omitted optional fields.
	code, env := machine(t, "epic", "show", sViewSparse, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("cockpit sparse view: exit %d %+v", code, env.Error)
	}
	var got map[string]any
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("cockpit sparse view missing lifecycle: %+v", got)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("cockpit sparse view missing obligations: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("cockpit sparse view fabricated %s=%v", absent, v)
		}
	}

	// Requesting ONLY omitted optional fields succeeds with an empty object.
	code, env = machine(t, "epic", "show", sViewSparse, "--hub", hub, "--fields", onlyOmitted)
	if code != 0 {
		t.Fatalf("cockpit sparse view only-omitted: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil || len(got) != 0 {
		t.Errorf("cockpit sparse view only-omitted: got %s (%v), want {}", env.Data, err)
	}

	// 2. Cockpit path with view.json and ALL optional fields populated.
	code, env = machine(t, "epic", "show", sViewFull, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("cockpit full view: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	for _, wantKey := range []string{"lifecycle", "obligations", "hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if _, ok := got[wantKey]; !ok {
			t.Errorf("cockpit full view missing %s: %+v", wantKey, got)
		}
	}
	if got["goal_path"] != "/me/epics/full.md" || got["grant_path"] != s.P.GrantPath(sViewFull) {
		t.Errorf("cockpit full view paths: goal=%v grant=%v", got["goal_path"], got["grant_path"])
	}

	// 3. Cockpit path BEFORE first narrator refresh (GapNoView) with grant:
	// lifecycle, obligations, goal_path, grant_path populated; hand_back/progress/narrative omitted.
	code, env = machine(t, "epic", "show", sNoViewGrant, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("pre-refresh with grant: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("pre-refresh with grant missing lifecycle: %+v", got)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("pre-refresh with grant missing obligations: %+v", got)
	}
	if got["goal_path"] != "/me/epics/pre-refresh.md" || got["grant_path"] != s.P.GrantPath(sNoViewGrant) {
		t.Errorf("pre-refresh with grant paths: goal=%v grant=%v, want %q %q", got["goal_path"], got["grant_path"], "/me/epics/pre-refresh.md", s.P.GrantPath(sNoViewGrant))
	}
	for _, absent := range []string{"hand_back", "progress", "narrative"} {
		if v, present := got[absent]; present {
			t.Errorf("pre-refresh with grant fabricated %s=%v", absent, v)
		}
	}
	// Full pre-refresh view records grant.json in sources and GapNoView in coverage_gaps.
	code, env = machine(t, "epic", "show", sNoViewGrant, "--hub", hub)
	if code != 0 {
		t.Fatalf("pre-refresh full view: exit %d %+v", code, env.Error)
	}
	var preView app.SessionView
	if err := json.Unmarshal(env.Data, &preView); err != nil {
		t.Fatal(err)
	}
	if preView.GoalPath != "/me/epics/pre-refresh.md" || preView.GrantPath != s.P.GrantPath(sNoViewGrant) {
		t.Errorf("pre-refresh SessionView paths: %+v", preView)
	}
	if !slices.Contains(preView.Sources, "grant.json") || !slices.Contains(preView.Sources, "lifecycle.json") {
		t.Errorf("pre-refresh sources %v, want lifecycle.json and grant.json", preView.Sources)
	}

	// 4. Cockpit path BEFORE first narrator refresh WITHOUT grant:
	// goal_path and grant_path stay omitted rather than fabricated.
	code, env = machine(t, "epic", "show", sNoViewBare, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("pre-refresh bare: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("pre-refresh bare missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("pre-refresh bare fabricated %s=%v", absent, v)
		}
	}

	// 5. In-pane ReadSessionView path: narrator reading own sparse view.
	t.Setenv("REX_SERVER", srv)
	t.Setenv("REX_BLOCK", "block:narr-sparse")
	code, env = machine(t, "epic", "show", "--fields", allOptional)
	if code != 0 {
		t.Fatalf("narrator ReadSessionView sparse: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("narrator sparse view missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("narrator sparse view fabricated %s=%v", absent, v)
		}
	}

	// 6. In-pane ReadSessionView path: narrator reading a view with lifecycle omitted too.
	t.Setenv("REX_BLOCK", "block:narr-nolc")
	code, env = machine(t, "epic", "show", "--fields", "lifecycle,obligations,hand_back")
	if code != 0 {
		t.Fatalf("narrator no-lifecycle view: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("narrator no-lifecycle view missing obligations: %+v", got)
	}
	for _, absent := range []string{"lifecycle", "hand_back"} {
		if v, present := got[absent]; present {
			t.Errorf("narrator no-lifecycle view fabricated %s=%v", absent, v)
		}
	}

	// 7. In-pane ReadSessionView path: personal agent reading linked Epic sparse view.
	t.Setenv("REX_BLOCK", "block:personal")
	code, env = machine(t, "epic", "show", sViewSparse, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("personal ReadSessionView sparse: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("personal sparse view missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("personal sparse view fabricated %s=%v", absent, v)
		}
	}

	if _, err := os.Stat(marker); err == nil {
		t.Error("epic show invoked rex or amq")
	}
}
