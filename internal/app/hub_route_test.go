package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/amq"
	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/rex"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// managedSend runs `mail send`/`mail reply` as the agent in block, with
// --json, and decodes what it printed.
func managedSend(t *testing.T, e Env, block, verb string, args ...string) (map[string]any, error) {
	t.Helper()
	var out, errOut strings.Builder
	_, err := e.ManagedMail(context.Background(), Location{Block: block}, verb, append(args, "--json"), nil, &out, &errOut)
	if err != nil {
		return nil, err
	}
	var v map[string]any
	if jerr := json.Unmarshal([]byte(out.String()), &v); jerr != nil {
		t.Fatalf("%s output %q: %v", verb, out.String(), jerr)
	}
	return v, nil
}

// routeWorld is a Hub with personal agents claude-01, claude-02, and
// claude-03 in sessions of their own, and narrator agy-05 of session:e,
// linked to the Hub with claude-02 preferred.
func routeWorld(t *testing.T) Env {
	t.Helper()
	e := realAmqEnv(t, &fakeTerm{})
	key := core.NewHubKey(fakeServer, "/hub")
	old := time.Now().Add(-time.Hour)
	for _, h := range []core.Handle{"claude-01", "claude-02", "claude-03"} {
		session := "session:" + string(h)
		put(t, e, seed{Handle: h, Kind: core.Claude, Role: core.PersonalRole, SessionID: session, AdoptedAt: old})
		putHub(t, e, session, key)
	}
	put(t, e, seed{Handle: "agy-05", Kind: core.Agy, Role: core.NarratorRole, SessionID: "session:e", AdoptedAt: old})
	for _, h := range []string{"claude-01", "claude-02", "claude-03", "agy-05"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:claude-02"}, PreferredPersonal: "claude-02", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	return e
}

// closingPane is a terminal whose block closes after its first inspection,
// as a pane the user closes while a send is being routed.
type closingPane struct {
	*fakeTerm
	block string
	seen  atomic.Int32
}

func (c *closingPane) InspectBlock(ctx context.Context, id string) (rex.Block, error) {
	if id == c.block && c.seen.Add(1) > 1 {
		return rex.Block{}, rex.ErrNotFound
	}
	return c.fakeTerm.InspectBlock(ctx, id)
}

// A recipient named twice is one recipient: routed once, so a pane that
// closes mid-send cannot split it into two recipients with no thread.
func TestNarratorRoutesARepeatedRecipientOnce(t *testing.T) {
	e := routeWorld(t)
	e.touchActivity(recordNamed(t, e, "claude-03"))
	pane := &closingPane{fakeTerm: e.Rex.(*fakeTerm), block: "block:claude-02"}
	e.Rex, e.RexOn = pane, func(string) Terminal { return pane }
	sent, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal,personal", "--kind", "status", "--subject", "progress", "--body", "b")
	if err != nil {
		t.Fatalf("--to personal,personal: %v", err)
	}
	if to, _ := sent["to"].([]any); len(to) != 1 {
		t.Fatalf("a repeated recipient reached %v", sent["to"])
	}
}

// A narrator mails its Hub's personal agent as `--to personal`: the
// preferred one while it is live and reachable, else the one the user spoke
// to last, else the preferred one's mailbox. A literal handle of one that
// departed takes the same path, and a reply to a departed one's message
// becomes a send to the live one on the reply's thread, subject, and kind,
// naming the original among its refs; the result names routed_to and
// rerouted_from, and the original's provenance is never rewritten.
func TestNarratorRoutesToLivePersonal(t *testing.T) {
	e := routeWorld(t)
	sent, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal", "--kind", "status", "--subject", "progress", "--body", "half way")
	if err != nil || sent["routed_to"] != "claude-02" || sent["rerouted_from"] != nil {
		t.Fatalf("to the live preferred one: %v %v", sent, err)
	}
	q, err := managedSend(t, e, "block:claude-02", "send", "--to", "agy-05", "--kind", "question", "--subject", "status?", "--body", "how is it")
	if err != nil {
		t.Fatal(err)
	}
	origID := q["id"].(string)
	origProv, ok, err := e.Store.ProvenanceOf(origID, "", "claude-02", []string{"agy-05"})
	if err != nil || !ok {
		t.Fatalf("the question's provenance: %v %v", ok, err)
	}
	leave(t, e, "claude-02")
	e.touchActivity(recordNamed(t, e, "claude-03"))
	for _, to := range []string{"personal", "claude-02"} {
		sent, err := managedSend(t, e, "block:agy-05", "send", "--to", to, "--kind", "status", "--subject", "s", "--body", "b")
		if err != nil || sent["routed_to"] != "claude-03" || sent["rerouted_from"] != "claude-02" {
			t.Errorf("--to %s with the preferred one gone: %v %v", to, sent, err)
		}
	}
	rep, err := managedSend(t, e, "block:agy-05", "reply", "--id", origID, "--body", "two of three Slices are in")
	if err != nil || rep["routed_to"] != "claude-03" || rep["rerouted_from"] != "claude-02" {
		t.Fatalf("a reply to the departed one: %v %v", rep, err)
	}
	newID := rep["id"].(string)
	hdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, newID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(amq.Inbox(e.Paths.Root(), "claude-03"), newID+".md"))
	if hdr.From != "agy-05" || hdr.Subject != "Re: status?" || hdr.Kind != "question" || hdr.Thread != "p2p/agy-05__claude-02" || !strings.Contains(string(raw), origID) {
		t.Errorf("the converted reply: %+v\n%s", hdr, raw)
	}
	if kept, err := e.admit(context.Background(), recordNamed(t, e, "claude-03")); err != nil || len(kept) != 3 {
		t.Errorf("claude-03 admitted %v %v", kept, err)
	}
	if again, _, _ := e.Store.ProvenanceOf(origID, "", "claude-02", []string{"agy-05"}); again.From != origProv.From || len(again.To) != 1 || again.To[0].Handle != "agy-05" {
		t.Errorf("the original's provenance changed: %+v", again)
	}
	// No live personal agent of the Hub: its inbox keeps it, and no
	// departed one's mailbox does.
	leave(t, e, "claude-01")
	leave(t, e, "claude-03")
	if sent, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal", "--subject", "s", "--body", "b"); err != nil || sent["routed_to"] != "hub" || sent["inbox_seq"] == nil {
		t.Errorf("no live personal agent: %v %v", sent, err)
	}
}

// A personal agent that departs (or is collected) leaves its linked
// narrators' unread mail to the Hub's most recent personal agent, each
// message once, as a new message naming the original (rerouted_from); with
// no personal agent of the Hub live, it waits, and the next one adopted
// there gets it, with its start notice naming the pending hand-back.
func TestDepartedPersonalRedelivery(t *testing.T) {
	e, term, hubDir := hubWorld(t)
	key := core.NewHubKey(fakeServer, hubDir)
	hookAs(t, e, term, "block:a", "s1", "", HookInput{})
	p1 := recordOf(t, e, handleIn(t, e, "block:a"))
	put(t, e, seed{Handle: "claude-02", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:p2", SessionID: "session:p2", AgentPID: os.Getpid(), AdoptedAt: time.Now()})
	putHub(t, e, "session:p2", key)
	put(t, e, seed{Handle: "agy-05", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", SessionID: "session:e", AdoptedAt: time.Now()})
	for _, h := range []string{"claude-02", "agy-05"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p2"}, PreferredPersonal: "claude-02", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:e", Server: fakeServer, Hub: key, State: store.EpicHandBack}); err != nil {
		t.Fatal(err)
	}
	sent, err := managedSend(t, e, "block:n", "send", "--to", "personal", "--kind", "status", "--subject", "hand-back ready", "--body", "the orchestrator handed back")
	if err != nil || sent["routed_to"] != "claude-02" {
		t.Fatalf("to the preferred one: %v %v", sent, err)
	}
	orig := sent["id"].(string)
	// claude-02's pane is gone: collection parks it, and its unread mail
	// goes to p1.
	term.mu.Lock()
	term.closed = append(term.closed, "block:p2")
	term.mu.Unlock()
	_ = e.Collect(context.Background())
	if recordNamed(t, e, "claude-02").Live() {
		t.Fatal("collection left claude-02 live")
	}
	r, ok, err := e.Store.Redelivered(orig)
	if err != nil || !ok || r.To != p1.Handle || r.Left != "claude-02" {
		t.Fatalf("redelivery %+v %v %v", r, ok, err)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), string(p1.Handle), amq.BoxUnread, r.NewID)
	var from string
	if err != nil || hdr.From != "agy-05" || hdr.Subject != "hand-back ready" || !hdr.ContextOf("rerouted_from", &from) || from != orig {
		t.Fatalf("redelivered message %+v %v", hdr, err)
	}
	if kept, err := e.admit(context.Background(), recordNamed(t, e, p1.Handle)); err != nil || len(kept) != 1 {
		t.Fatalf("p1 admitted %v %v", kept, err)
	}
	// Once: finishing the departure again delivers nothing more.
	if err := e.redeliverFrom(context.Background(), recordNamed(t, e, "claude-02")); err != nil {
		t.Fatal(err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), string(p1.Handle)); len(ids) != 1 {
		t.Fatalf("p1 holds %v after a second try", ids)
	}
	// p1 departs too, with the copy unread and no personal agent left: it
	// waits; the next personal agent of the Hub gets it.
	if err := e.Depart(context.Background(), Location{Block: "block:a"}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if recordNamed(t, e, p1.Handle).Live() {
		t.Fatal("p1 did not depart")
	}
	if _, ok, _ := e.Store.Redelivered(r.NewID); ok {
		t.Fatal("redelivered with no personal agent live")
	}
	n := hookAs(t, e, term, "block:c", "c1", "", HookInput{})
	p3 := recordOf(t, e, handleIn(t, e, "block:c"))
	if p3.Role != core.PersonalRole {
		t.Fatalf("block:c adopted as %q", p3.Role)
	}
	if r2, ok, _ := e.Store.Redelivered(r.NewID); !ok || r2.To != p3.Handle {
		t.Fatalf("the pending mail on the next adoption: %+v %v", r2, ok)
	}
	if !strings.Contains(n.Notice, "1 linked Epic has a pending hand-back: `rex-amq-adapter epic list`") {
		t.Errorf("start notice lacks the obligation line:\n%s", n.Notice)
	}
}

// hub notify rings one live personal agent of the Hub: the one the user
// spoke to last (ties to the first handle), the one --personal names, and
// on a replay the one it rang first; with none live it says so, starting
// nothing.
func TestHubNotifyMostRecent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, term := notifyWorld(t, root, root, root)
	now := time.Now()
	e.Now = func() time.Time { return now }
	key := core.NewHubKey(fakeServer, root)
	for _, h := range []string{"claude-01", "codex-02", "codex-03"} {
		putHub(t, e, "session:"+h, key)
		s := seedOf(recordNamed(t, e, core.Handle(h)))
		s.AdoptedAt = now.Add(-time.Hour)
		put(t, e, s)
	}
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:1", EventID: "ev-tie", Hub: root}); err != nil || res.To != "claude-01" {
		t.Fatalf("a tie: %+v %v", res, err)
	}
	e.touchActivity(recordNamed(t, e, "codex-03"))
	for _, c := range []struct {
		r    NotifyRequest
		want core.Handle
	}{
		{NotifyRequest{Ref: "inbox:2", EventID: "ev-2"}, "codex-03"},
		{NotifyRequest{Ref: "inbox:3", EventID: "ev-3", Hub: root}, "codex-03"},
		{NotifyRequest{Ref: "inbox:4", EventID: "ev-4", Personal: "codex-02"}, "codex-02"},
	} {
		if res, err := notify(t, e, c.r); err != nil || res.Status != NotifyNotified || res.To != c.want {
			t.Errorf("%+v: %+v %v", c.r, res, err)
		}
	}
	leave(t, e, "codex-03")
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:2", EventID: "ev-2"}); err != nil || !res.Deduped || res.To != "codex-03" {
		t.Errorf("a replay: %+v %v", res, err)
	}
	leave(t, e, "claude-01")
	leave(t, e, "codex-02")
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:5", EventID: "ev-5", Hub: root}); err != nil || res.Status != NotifyNoLivePersonal {
		t.Errorf("none live: %+v %v", res, err)
	}
	noLaunches(t, term)
}

// departDuringPost runs a callback immediately before AMQ writes the recipient
// inbox, reproducing mid-delivery personal departure races deterministically.
type departDuringPost struct {
	Queue
	beforePost func()
}

func (q departDuringPost) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if q.beforePost != nil {
		q.beforePost()
	}
	return q.Queue.Post(ctx, root, verb, args...)
}

// F1 (managed.post): When the routed personal agent departs and finishes
// finishDeparture (clearing Unfinished=false on an empty inbox) immediately
// before AMQ.Post writes its inbox, managed.post detects !rec.Live() post-send
// and immediately fails the message over to the Hub's live personal peer.
func TestMidDeliveryPersonalDepartureFailsOverToLivePeer(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	e.touchActivity(recordNamed(t, e, "claude-03"))

	real := e.AMQ
	var departed atomic.Bool
	e.AMQ = departDuringPost{
		Queue: real,
		beforePost: func() {
			if !departed.CompareAndSwap(false, true) {
				return
			}
			// Park claude-02 before AMQ writes its inbox; finishDeparture sees
			// an empty inbox and clears Unfinished=false.
			if err := e.park(ctx, recordNamed(t, e, "claude-02"), store.DepartSessionEnd); err != nil {
				t.Errorf("park claude-02: %v", err)
			}
		},
	}

	sent, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal", "--subject", "hand-back", "--body", "ready", "--op-id", "mid-dep-1")
	if err != nil {
		t.Fatalf("managedSend: %v", err)
	}
	origID, _ := sent["id"].(string)
	if origID == "" {
		t.Fatalf("expected delivered origID, got %v", sent)
	}
	p2 := recordNamed(t, e, "claude-02")
	if p2.Live() {
		t.Fatalf("setup: claude-02 stayed live")
	}
	if d := p2.departure(); d == nil || d.Unfinished {
		t.Fatalf("setup: expected claude-02 departure finished before AMQ write, got %+v", d)
	}

	// Without waiting for Collect or a new adoption, live peer claude-03 must
	// already hold the failover copy and admit it cleanly.
	r, ok, err := e.Store.Redelivered(origID)
	if err != nil || !ok || r.To != "claude-03" || r.Left != "claude-02" {
		t.Fatalf("redelivery of %s: %+v ok=%v err=%v, want To=claude-03", origID, r, ok, err)
	}
	c3Unread, err := amq.Unread(e.Paths.Root(), "claude-03")
	if err != nil || len(c3Unread) != 1 || c3Unread[0] != r.NewID {
		t.Fatalf("claude-03 unread = %v (%v), want [%s]", c3Unread, err, r.NewID)
	}
	if kept, err := e.admit(ctx, recordNamed(t, e, "claude-03")); err != nil || len(kept) != 1 || kept[0] != r.NewID {
		t.Fatalf("claude-03 admit = %v (%v), want [%s]", kept, err, r.NewID)
	}

	// Retrying the same --op-id replays without posting duplicates.
	e.AMQ = real
	replay, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal", "--subject", "hand-back", "--body", "ready", "--op-id", "mid-dep-1")
	if err != nil || replay["id"] != origID {
		t.Fatalf("op-id replay after mid-delivery failover: %v %v", replay, err)
	}
	if c3After, _ := amq.Unread(e.Paths.Root(), "claude-03"); len(c3After) != 1 {
		t.Errorf("claude-03 unread after replay = %v, want 1", c3After)
	}
}

// F1 (redeliverOne): When a failover recipient itself departs and finishes its
// departure mid-Env.post while another Hub personal peer is live, redeliverOne
// follows up outside LockRedelivery and delivers to the next live peer instead
// of stranding the failover copy.
func TestRedeliverOneTargetDepartsMidPostFailsOverToNextLivePeer(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	// Make claude-03 most recent so claude-02's departure selects claude-03 first,
	// while claude-01 stays live as the fallback peer.
	e.touchActivity(recordNamed(t, e, "claude-03"))

	sent, err := managedSend(t, e, "block:agy-05", "send", "--to", "personal", "--subject", "chain", "--body", "keep going")
	if err != nil || sent["routed_to"] != "claude-02" {
		t.Fatalf("initial send: %v %v", sent, err)
	}
	origID, _ := sent["id"].(string)

	real := e.AMQ
	var departedC3 atomic.Bool
	e.AMQ = departDuringPost{
		Queue: real,
		beforePost: func() {
			if !departedC3.CompareAndSwap(false, true) {
				return
			}
			// Park claude-03 mid-redeliverOne before AMQ writes claude-03's copy.
			if err := e.park(ctx, recordNamed(t, e, "claude-03"), store.DepartSessionEnd); err != nil {
				t.Errorf("park claude-03: %v", err)
			}
		},
	}

	if err := e.park(ctx, recordNamed(t, e, "claude-02"), store.DepartSessionEnd); err != nil {
		t.Fatalf("park claude-02: %v", err)
	}
	r1, ok, err := e.Store.Redelivered(origID)
	if err != nil || !ok || r1.To != "claude-03" {
		t.Fatalf("first hop redelivery of %s: %+v ok=%v err=%v", origID, r1, ok, err)
	}
	r2, ok, err := e.Store.Redelivered(r1.NewID)
	if err != nil || !ok || r2.Left != "claude-03" || r2.To != "claude-01" {
		t.Fatalf("second hop redelivery of %s: %+v ok=%v err=%v, want Left=claude-03 To=claude-01", r1.NewID, r2, ok, err)
	}
	c1Unread, err := amq.Unread(e.Paths.Root(), "claude-01")
	if err != nil || len(c1Unread) != 1 || c1Unread[0] != r2.NewID {
		t.Fatalf("claude-01 unread = %v (%v), want [%s]", c1Unread, err, r2.NewID)
	}
	if kept, err := e.admit(ctx, recordNamed(t, e, "claude-01")); err != nil || len(kept) != 1 || kept[0] != r2.NewID {
		t.Fatalf("claude-01 admit = %v (%v), want [%s]", kept, err, r2.NewID)
	}
}

// F1 (Collect safety net): If an unread linked-narrator message lands in a
// departed personal agent's mailbox after its departure already finished
// (Unfinished=false, e.g., caller crashed right after AMQ.Post before post-send
// failover), Collect still redelivers it to a live Hub personal peer.
func TestCollectFailsOverUnreadMailInFinishedDepartedPersonal(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	e.touchActivity(recordNamed(t, e, "claude-03"))

	// Depart claude-02 cleanly while its inbox is empty (Unfinished=false).
	if err := e.park(ctx, recordNamed(t, e, "claude-02"), store.DepartSessionEnd); err != nil {
		t.Fatalf("park claude-02: %v", err)
	}
	p2 := recordNamed(t, e, "claude-02")
	if p2.Live() || p2.departure() == nil || p2.departure().Unfinished {
		t.Fatalf("setup: expected finished departure for claude-02, got live=%v dep=%+v", p2.Live(), p2.departure())
	}

	// Simulate AMQ delivery landing in departed claude-02's inbox after
	// finishDeparture completed, without managed.post's post-send hook running.
	sent, _, err := e.post(ctx, Outgoing{
		Op:   core.Operation{Kind: core.OpSend},
		From: "agy-05",
		To:   []core.Handle{"claude-02"},
		Args: []string{"--subject", "late arrival", "--body", "do not strand"},
	})
	if err != nil || sent.ID == "" {
		t.Fatalf("direct post to departed claude-02: %+v %v", sent, err)
	}
	if c3Before, _ := amq.Unread(e.Paths.Root(), "claude-03"); len(c3Before) != 0 {
		t.Fatalf("setup: claude-03 unread before Collect = %v, want empty", c3Before)
	}

	if err := e.Collect(ctx); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	r, ok, err := e.Store.Redelivered(sent.ID)
	if err != nil || !ok || r.Left != "claude-02" || r.To != "claude-03" {
		t.Fatalf("Collect redelivery of %s: %+v ok=%v err=%v, want To=claude-03", sent.ID, r, ok, err)
	}
	c3After, err := amq.Unread(e.Paths.Root(), "claude-03")
	if err != nil || len(c3After) != 1 || c3After[0] != r.NewID {
		t.Fatalf("claude-03 unread after Collect = %v (%v), want [%s]", c3After, err, r.NewID)
	}
	if kept, err := e.admit(ctx, recordNamed(t, e, "claude-03")); err != nil || len(kept) != 1 || kept[0] != r.NewID {
		t.Fatalf("claude-03 admit = %v (%v), want [%s]", kept, err, r.NewID)
	}
}
