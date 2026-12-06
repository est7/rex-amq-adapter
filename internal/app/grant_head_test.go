package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/fault"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// Once an amendment is approved, every reader of the Epic's grant names
// its head: epic grant, the lead's start notice and its receipt, epic show
// (the session view), and epic list (the cockpit).
func TestGrantReadersNameTheHead(t *testing.T) {
	e, _, goal := amendWorld(t)
	v2 := strings.NewReplacer("SCOPE: propose", "SCOPE: land", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), Asked: "merge it yourself", OpID: "op-1"})
	lead := recordNamed(t, e, "agy-05")
	if n := e.grantNotice(lead); !strings.Contains(n, "Goal: "+goal) || !strings.Contains(n, "Grant: "+e.Paths.GrantPath("session:e")) {
		t.Fatalf("the start notice at r1: %s", n)
	}
	if _, err := approve(e, userEnv, p, ""); err != nil {
		t.Fatal(err)
	}
	md, snap := e.Paths.RevisionMarkdownPath("session:e", 2), e.Paths.RevisionGoalPath("session:e", 2)

	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.GrantPath != md || *g.Contract != snap {
		t.Errorf("epic grant: %+v", g)
	}
	n := e.grantNotice(lead)
	if !strings.Contains(n, "Goal: "+snap) || !strings.Contains(n, "Grant: "+md+" (revision r2") || strings.Contains(n, goal) {
		t.Errorf("the start notice: %s", n)
	}
	g, ok := e.leadGrant(lead)
	if !ok {
		t.Fatal("the lead has no grant")
	}
	r := grantReceipt(g)
	if !r.Complete() || !strings.Contains(r.Render(), "revision r2") || !strings.Contains(r.Render(), "> merge it yourself") || !strings.Contains(r.Render(), "- contract_path: "+snap) {
		t.Errorf("the receipt:\n%s", r.Render())
	}

	raw, err := e.ReadCockpitView(context.Background(), userEnv, CockpitViewRequest{Session: "session:e"})
	if err != nil {
		t.Fatal(err)
	}
	var v SessionView
	if err := json.Unmarshal(raw, &v); err != nil || v.GoalPath != snap || v.GrantPath != md || v.GrantRevision != 2 {
		t.Errorf("epic show: %+v %v", v, err)
	}
	raw, err = e.ReadCockpitView(context.Background(), userEnv, CockpitViewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var c CockpitView
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(c.Epics, func(x CockpitEpic) bool { return x.SessionID == "session:e" })
	if i < 0 || c.Epics[i].GoalPath != snap || c.Epics[i].GrantRevision != 2 {
		t.Errorf("epic list: %+v", c.Epics)
	}
	if goalPath, grantPath := e.grantPaths("session:e"); goalPath != snap || grantPath != md {
		t.Errorf("grantPaths: %s %s", goalPath, grantPath)
	}

	// A chain that does not verify leaves the receipt incomplete.
	if err := chmodWrite(e.Paths.GrantPath("session:e"), "run the cache goal", "run every goal"); err != nil {
		t.Fatal(err)
	}
	g, _ = e.leadGrant(lead)
	if r := grantReceipt(g); r.Complete() || !strings.Contains(r.Render(), "revision chain does not verify") {
		t.Errorf("the receipt over a broken chain:\n%s", r.Render())
	}
}

// handBackWorld is closeWorld with a notarized grant on session:epic, its
// Hub linked so the personal agent in block:me proposes and approves
// amendments, and the lead in block:o.
func handBackWorld(t *testing.T) (e Env, personal func(string) string, lead Location, closer Location) {
	t.Helper()
	e, _, loc := closeWorld(t)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 9001}}, nil }
	hub := physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	putHub(t, e, "session:me", key)
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, PreferredPersonal: "claude-01",
		Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-01", RelayedAt: e.Now(), SessionID: "session:epic"}); err != nil {
		t.Fatal(err)
	}
	return e, paneEnv("block:me"), Location{Block: "block:o"}, loc
}

func recordPinned(e Env, lead Location, r HandBackRequest) (store.HandBack, bool, error) {
	return e.RecordHandBackWith(context.Background(), lead, r)
}

func dryClose(e Env, loc Location) error {
	_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, DryRun: true})
	return err
}

func headSHA(t *testing.T, e Env, k int) string {
	t.Helper()
	c, _, err := e.Store.GrantChain("session:epic")
	if err != nil || len(c.Links) < k {
		t.Fatalf("chain %+v %v", c, err)
	}
	return c.Links[k-1].SHA256
}

// The hand-back pin (spec 2.5, 2.7): an undeclared hand-back counts as r1,
// so close takes it while the head is r1 and refuses it at r2. A hand-back
// declared under r1 is refused at close once r2 commits; the same report
// declared under r2 with a fresh op id is a new hand-back, which close
// takes, while the old op id with it is a conflict. A declaration that
// matches no revision is refused before anything is recorded. Closing
// voids the amendments still pending.
func TestCloseRefusesAHandBackBelowTheHead(t *testing.T) {
	e, personal, lead, closer := handBackWorld(t)
	const report = "## Review queue\n- S1 merged\n"
	h, _, err := recordPinned(e, lead, HandBackRequest{Body: report})
	if err != nil || h.Seq != 1 || h.GrantRevision != 0 || h.DeclaredRevision() != 1 {
		t.Fatalf("undeclared hand-back: %+v %v", h, err)
	}
	if err := dryClose(e, closer); err != nil {
		t.Fatalf("close on an undeclared hand-back at r1: %v", err)
	}

	p, err := e.ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	err = dryClose(e, closer)
	if reasonOf(err) != "stale_hand_back" {
		t.Fatalf("close on an undeclared hand-back at r2: %v", err)
	}
	if f, _ := fault.As(err); f.Details["head_revision"] != 2 || f.Details["hand_back_revision"] != 1 {
		t.Errorf("details %+v", f.Details)
	}

	r1, r2 := headSHA(t, e, 1), headSHA(t, e, 2)
	for label, c := range map[string]struct {
		r    HandBackRequest
		want func(error) bool
	}{
		"a revision without its digest": {HandBackRequest{Body: report, GrantRevision: 2}, func(err error) bool { return errors.Is(err, ErrUsage) }},
		"a digest without its revision": {HandBackRequest{Body: report, GrantSHA256: r2}, func(err error) bool { return errors.Is(err, ErrUsage) }},
		"another revision's digest":     {HandBackRequest{Body: report, GrantRevision: 2, GrantSHA256: r1}, func(err error) bool { return reasonOf(err) == "grant_mismatch" }},
		"a revision past the head":      {HandBackRequest{Body: report, GrantRevision: 3, GrantSHA256: r2}, func(err error) bool { return reasonOf(err) == "grant_mismatch" }},
	} {
		if _, _, err := recordPinned(e, lead, c.r); !c.want(err) {
			t.Errorf("%s: %v", label, err)
		}
		if _, err := e.PreviewHandBackWith(lead, c.r); !c.want(err) {
			t.Errorf("%s, previewed: %v", label, err)
		}
	}

	h, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1", GrantRevision: 1, GrantSHA256: r1})
	if err != nil || !changed || h.Seq != 2 || h.GrantRevision != 1 {
		t.Fatalf("the report declared under r1: %+v %v", h, err)
	}
	if reasonOf(dryClose(e, closer)) != "stale_hand_back" {
		t.Error("close took a hand-back declared under r1 at r2")
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1", GrantRevision: 2, GrantSHA256: r2}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Errorf("the r1 op id re-declared under r2: %v", err)
	}
	h, changed, err = recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2", GrantRevision: 2, GrantSHA256: r2})
	if err != nil || !changed || h.Seq != 3 || h.GrantRevision != 2 || h.GrantSHA256 != r2 {
		t.Fatalf("the same report re-declared under r2: %+v %v", h, err)
	}
	if again, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2", GrantRevision: 2, GrantSHA256: r2}); err != nil || changed || again.Seq != 3 {
		t.Errorf("a retry under hb-2: %+v %v %v", again, changed, err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	if latest, _ := lc.LatestHandBack(); latest.Seq != 3 || latest.GrantRevision != 2 || latest.GrantSHA256 != r2 {
		t.Errorf("the lifecycle's latest %+v", latest)
	}
	hub := lc.Hub.Dir()
	x, _ := e.Store.HubInbox(hub)
	var rows []string
	for _, r := range x {
		if r.Kind == store.InboxHandBack {
			rows = append(rows, fmt.Sprintf("%d %d %s", r.HandBackSeq, r.GrantRevision, r.GrantSHA256))
		}
	}
	if want := []string{"1 0 ", "2 1 " + r1, "3 2 " + r2}; !slices.Equal(rows, want) {
		t.Errorf("handback rows %q, want %q", rows, want)
	}

	pending, err := e.ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "and the audit log", OpID: "am-op-2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err != nil {
		t.Fatalf("close on the r2 hand-back: %v", err)
	}
	all, err := e.ListAmendments(personal, AmendListRequest{All: true})
	if i := slices.IndexFunc(all, func(v AmendView) bool { return v.AmID == pending.AmID }); err != nil || i < 0 || all[i].State != store.AmendVoid || all[i].Reason != "epic_closed" {
		t.Errorf("the pending amendment after close: %+v %v", all, err)
	}
}

// chmodWrite replaces old with new in the read-only file at path.
func chmodWrite(path, old, new string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !strings.Contains(string(b), old) {
		return errors.New(path + " does not hold " + old)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644)
}
