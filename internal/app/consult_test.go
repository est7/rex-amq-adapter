package app

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/amq"
	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/fault"
	"github.com/est7/rex-amq-adapter/internal/rex"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// consultWorld is a Hub whose session session:s holds the personal agent of
// block:a; personal returns it as the Operator.
func consultWorld(t *testing.T) (e Env, term *fakeTerm, hubDir string, personal Operator) {
	t.Helper()
	e, term, hubDir = hubWorld(t)
	e.TranscriptHome = t.TempDir()
	trustTemp(t, e)
	hookAs(t, e, term, "block:a", "s1", "", HookInput{})
	rec, ok, err := e.agentAt("block:a")
	if err != nil || !ok || rec.Role != core.PersonalRole {
		t.Fatalf("the personal agent: %+v %v %v", rec, ok, err)
	}
	return e, term, hubDir, Operator{Agent: &rec, Loc: Location{Server: fakeServer, Block: "block:a"}}
}

func openConsult(t *testing.T, e Env, op Operator, name string, extra ...func(*ConsultRequest)) ConsultResult {
	t.Helper()
	r := ConsultRequest{Name: name, Harness: "claude", Asked: "ask about " + name, OpID: "op:" + name}
	for _, f := range extra {
		f(&r)
	}
	res, err := e.OpenConsult(context.Background(), op, r)
	if err != nil {
		t.Fatalf("consult open %s: %v", name, err)
	}
	return res
}

// startConsult runs res's bootstrap as a real process of its own (pid) and
// adopts it there, as the harness's first hook would, under that ancestry.
func startConsult(t *testing.T, e *Env, term *fakeTerm, res ConsultResult, session string) (agent, int) {
	t.Helper()
	pid := orphan(t)
	if err := e.bindConsultProcess(context.Background(), res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[res.Block] = rex.Process{PID: pid, Name: "pi", Cwd: res.Cwd}
	term.label = core.ConsultantRole + " | x"
	term.mu.Unlock()
	defer func() {
		term.mu.Lock()
		term.label = ""
		term.mu.Unlock()
	}()
	prev := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	defer func() { e.Ancestors = prev }()
	a, err := e.Adopt(context.Background(), Location{Block: res.Block}, core.Pi, HookInput{SessionID: session, AgentPID: pid, Consult: res.Receipt()})
	if err != nil {
		t.Fatalf("adopt the consultant: %v", err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(a.Agent.Handle)) })
	return a.Agent, pid
}

func faultOf(err error) (fault.Code, string) {
	f, ok := fault.As(err)
	if !ok {
		return "", ""
	}
	reason, _ := f.Details["reason"].(string)
	return f.Code, reason
}

// The host is the caller's own Hub session for a personal agent, the pane's
// for a shell in a Hub session, --session's, or the one live Hub session of
// the Hub; none is not_found (exit 4, no_hub_session) and several a
// conflict (exit 5) naming them; a refusal launches nothing.
func TestConsultHostSelection(t *testing.T) {
	e, term, hubDir, personal := consultWorld(t)
	ctx := context.Background()
	if res := openConsult(t, e, personal, "own"); res.SessionID != "session:s" || res.OwnerHandle != personal.Agent.Handle || res.Status != ConsultLaunched {
		t.Fatalf("a personal agent's own Hub: %+v", res)
	}
	if l := term.launches[0]; term.windows[l.Block] == term.windows["block:a"] || !slices.Contains(term.newTabs, l.Window) {
		t.Fatalf("the consult did not get a tab of its own in the Hub session: %+v", l)
	}
	// A shell in a Hub session's pane (no agent in it).
	shell := Operator{Loc: Location{Server: fakeServer, Block: "block:b"}}
	if res := openConsult(t, e, shell, "shell"); res.SessionID != "session:s" || res.OwnerHandle != "" {
		t.Fatalf("a shell in the Hub session: %+v", res)
	}
	outside := Operator{}
	if res := openConsult(t, e, outside, "unique"); res.SessionID != "session:s" {
		t.Fatalf("the one live Hub session: %+v", res)
	}
	if res := openConsult(t, e, outside, "named", func(r *ConsultRequest) { r.Session = "session:s" }); res.SessionID != "session:s" {
		t.Fatalf("--session: %+v", res)
	}
	launched := len(term.launches)

	// Several: exit 5 with both ids.
	putHub(t, e, "session:t", core.NewHubKey(fakeServer, hubDir))
	_, err := e.OpenConsult(ctx, outside, ConsultRequest{Name: "two", Harness: "claude", Asked: "x"})
	if code, reason := faultOf(err); code != fault.Conflict || fault.ExitCode(code) != 5 || reason != "several_hub_sessions" {
		t.Fatalf("several Hub sessions: %v", err)
	}
	if f, _ := fault.As(err); !slices.Equal(f.Details["candidates"].([]string), []string{"session:s", "session:t"}) {
		t.Errorf("candidates %v", f.Details["candidates"])
	}
	// None: another Hub, or a session that is no live Hub's.
	for name, r := range map[string]ConsultRequest{
		"no Hub session": {Name: "none", Harness: "claude", Asked: "x", Hub: t.TempDir()},
		"not a Hub's":    {Name: "none", Harness: "claude", Asked: "x", Session: "session:nope"},
	} {
		_, err := e.OpenConsult(ctx, outside, r)
		if code, reason := faultOf(err); code != fault.NotFound || fault.ExitCode(code) != 4 || reason != "no_hub_session" || !errors.Is(err, ErrNoHubSession) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(term.launches) != launched || len(term.sessions_) != 0 {
		t.Fatalf("a refused consult launched %d tabs, %d sessions", len(term.launches)-launched, len(term.sessions_))
	}
	if p, ok, _ := e.Store.SessionPolicy("session:s"); !ok || !p.Hub() {
		t.Fatalf("the Hub's policy changed: %+v", p)
	}
}

// One op id is one consultation: the same request replays it, even closed;
// another request under it is a conflict; a launch whose reply was lost
// fails closed; two op ids are two consultations.
func TestConsultReceiptReplay(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	first := openConsult(t, e, personal, "q")
	again := openConsult(t, e, personal, "q")
	if !again.Replayed || again.Block != first.Block || len(term.launches) != 1 {
		t.Fatalf("replay %+v of %+v, %d launches", again, first, len(term.launches))
	}
	_, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "q", Harness: "claude", Asked: "another question", OpID: "op:q"})
	if code, reason := faultOf(err); code != fault.Conflict || reason != "op_id_reused" {
		t.Fatalf("another request under the op id: %v", err)
	}
	other := openConsult(t, e, personal, "q", func(r *ConsultRequest) { r.OpID = "op:q2" })
	if other.Block == first.Block || len(term.launches) != 2 {
		t.Fatalf("two op ids gave one consult: %+v", other)
	}
	// After close, the same op id still replays, and opens nothing.
	if _, err := e.CloseConsult(ctx, personal, first.Block, false, false); err != nil {
		t.Fatalf("close an unadopted consult by block: %v", err)
	}
	if res := openConsult(t, e, personal, "q"); !res.Replayed || res.Status != store.ConsultClosed || len(term.launches) != 2 {
		t.Fatalf("replay after close: %+v, %d launches", res, len(term.launches))
	}
	// A lost reply: Rex opened the tab, the reply never came.
	term.mu.Lock()
	term.launchThenFail = errors.New("rex timed out")
	term.mu.Unlock()
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"}); err == nil {
		t.Fatal("a lost reply reported a consult")
	}
	term.mu.Lock()
	term.launchThenFail = nil
	term.mu.Unlock()
	_, err = e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"})
	if code, reason := faultOf(err); code != fault.Conflict || reason != "uncertain_binding" {
		t.Fatalf("a retry after a lost reply: %v", err)
	}
	if len(term.launches) != 3 {
		t.Fatalf("a retry after a lost reply opened another tab: %d launches", len(term.launches))
	}
}

// Close checks the binding, then activity, and only then departs: a busy
// consultant is refused unless forced, a replaced foreground or a moved
// block even when forced, and a refused close leaves the agent adopted and
// running. Closing one of two consults leaves the other and the personal
// tab; an unadopted one closes by its block.
func TestConsultClose(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	one, two := openConsult(t, e, personal, "one"), openConsult(t, e, personal, "two")
	c1, pid1 := startConsult(t, &e, term, one, "c1")
	c2, _ := startConsult(t, &e, term, two, "c2")
	if c1.Role != core.ConsultantRole || c2.Role != core.ConsultantRole {
		t.Fatalf("roles %q %q", c1.Role, c2.Role)
	}
	stillUp := func(what string, h core.Handle) {
		t.Helper()
		if r := recordNamed(t, e, h); !r.Live() || !r.Adopted() || r.Role != core.ConsultantRole {
			t.Fatalf("%s: the consultant was detached: %+v", what, r)
		}
		if slices.Contains(term.closed, one.Block) {
			t.Fatalf("%s: the block closed", what)
		}
	}
	term.mu.Lock()
	term.states = map[string]rex.Status{one.Block: {State: "working"}}
	term.mu.Unlock()
	_, err := e.CloseConsult(ctx, personal, one.Block, false, false)
	if code, reason := faultOf(err); code != fault.Busy || reason != "not_at_rest" {
		t.Fatalf("a busy consultant: %v", err)
	}
	stillUp("busy", c1.Handle)
	// Another program in the foreground: refused even with --force.
	term.mu.Lock()
	term.fgs[one.Block] = rex.Process{PID: orphan(t), Name: "vim"}
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a replaced foreground with --force: %v", err)
	}
	stillUp("replaced foreground", c1.Handle)
	term.mu.Lock()
	term.fgs[one.Block] = rex.Process{PID: pid1, Name: "pi"}
	// A user split beside it in its tab.
	term.windows["block:split"] = term.windows[one.Block]
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a split beside it with --force: %v", err)
	}
	stillUp("split", c1.Handle)
	term.mu.Lock()
	delete(term.windows, "block:split")
	// Moved out of its tab.
	w := term.windows[one.Block]
	term.windows[one.Block] = "window:1"
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a moved block with --force: %v", err)
	}
	stillUp("moved", c1.Handle)
	term.mu.Lock()
	term.windows[one.Block] = w
	term.mu.Unlock()
	// Forced past the activity: closed, only that block.
	res, err := e.CloseConsult(ctx, personal, one.Block, true, false)
	if err != nil || res.Action != "closed" || res.Pane != PaneClosed || !slices.Equal(term.closed, []string{one.Block}) {
		t.Fatalf("forced close: %+v %v, closed %v", res, err, term.closed)
	}
	if r := recordNamed(t, e, c1.Handle); r.Live() {
		t.Fatalf("closed, yet live: %+v", r)
	}
	if r := recordNamed(t, e, c2.Handle); !r.Live() {
		t.Fatal("the other consult went with it")
	}
	if r, _, _ := e.agentAt("block:a"); !r.Live() || r.Role != core.PersonalRole {
		t.Fatal("the personal agent went with it")
	}
	if len(term.killed) != 0 {
		t.Fatalf("a session was killed: %v", term.killed)
	}
	// Again: already closed, nothing more.
	if res, err := e.CloseConsult(ctx, personal, one.Block, false, false); err != nil || res.Action != "already_closed" {
		t.Fatalf("a second close: %+v %v", res, err)
	}
	// An unadopted consult closes by its block.
	three := openConsult(t, e, personal, "three")
	if res, err := e.CloseConsult(ctx, personal, three.Block, false, false); err != nil || res.Action != "closed" || !slices.Contains(term.closed, three.Block) {
		t.Fatalf("an unadopted consult: %+v %v", res, err)
	}
	// Its harness exits on its own: the tab is gone, the consult exited.
	term.mu.Lock()
	delete(term.windows, two.Block)
	term.closed = append(term.closed, two.Block)
	term.mu.Unlock()
	if res, err := e.CloseConsult(ctx, personal, two.Block, false, false); err != nil || res.Action != "exited" {
		t.Fatalf("a consult whose tab is gone: %+v %v", res, err)
	}
	if _, err := e.CloseConsult(ctx, personal, "block:nope", false, false); !errors.Is(err, ErrRefused) && func() bool { c, _ := faultOf(err); return c != fault.NotFound }() {
		t.Fatalf("an unknown block: %v", err)
	}
	list, err := e.ListConsults(ctx, personal, "", true)
	if err != nil || len(list) != 3 {
		t.Fatalf("list --include-closed: %+v %v", list, err)
	}
	if open, _ := e.ListConsults(ctx, personal, "", false); len(open) != 0 {
		t.Fatalf("list of open consults: %+v", open)
	}
}

// A consult's processes are fenced from the Operator and the user before
// its adoption, after a refused one, and after, with the environment they
// inherited or none (env -i), until it is closed; outside callers and the
// user still pass.
func TestConsultPreAdoptionGuard(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	res := openConsult(t, e, personal, "fenced")
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	if err := e.bindConsultProcess(ctx, res.Receipt(), orphan(t)); err == nil {
		t.Fatal("a second process bound the launch")
	}
	inherited := map[string]string{"REX_BLOCK": res.Block, "REX_SESSION": "session:s", "REX_SERVER": fakeServer, ConsultEnv: res.Receipt()}
	envs := map[string]func(string) string{
		"inherited": func(k string) string { return inherited[k] },
		"env -i":    func(string) string { return "" },
	}
	fenced := func(when string) {
		t.Helper()
		e.Ancestors = func() ([]proc, error) { return []proc{{PID: os.Getpid()}, {PID: pid}}, nil }
		defer func() { e.Ancestors = nil }()
		for name, getenv := range envs {
			for gate, err := range map[string]error{"operator": e.OperatorGate(getenv, false), "human": e.HumanGate(getenv)} {
				if code, reason := faultOf(err); code != fault.GuardDenied || fault.ExitCode(code) != 6 || reason != GuardConsult {
					t.Errorf("%s, %s, %s gate: %v", when, name, gate, err)
				}
			}
			if _, err := e.ResolveOperator(getenv); err == nil {
				t.Errorf("%s, %s: resolved as the Operator", when, name)
			}
		}
	}
	fenced("before adoption")

	// A refused adoption: a hook naming another receipt.
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	term.mu.Lock()
	term.fgs[res.Block] = rex.Process{PID: pid, Name: "pi", Cwd: res.Cwd}
	term.mu.Unlock()
	if _, err := e.Adopt(ctx, Location{Block: res.Block}, core.Pi, HookInput{SessionID: "f1", AgentPID: pid, Consult: "forged"}); err == nil {
		t.Fatal("a forged consult token was adopted")
	}
	e.Ancestors = nil
	fenced("after a refused adoption")

	// Outside callers pass: a user's shell, a Desktop agent (no agent above).
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 999999}}, nil }
	for name, getenv := range map[string]func(string) string{
		"the user's shell": func(string) string { return "" },
		"a Desktop agent":  func(k string) string { return map[string]string{"CODEX_THREAD_ID": "desktop"}[k] },
	} {
		if err := e.OperatorGate(getenv, false); err != nil {
			t.Errorf("%s refused as the Operator: %v", name, err)
		}
	}
	if err := e.HumanGate(func(string) string { return "" }); err != nil {
		t.Errorf("the user refused as the human: %v", err)
	}
	e.Ancestors = nil

	// After close, the process is no consult's any more.
	if _, err := e.CloseConsult(ctx, personal, res.Block, true, false); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	if err := e.fenceConsult(); err != nil {
		t.Errorf("a closed consult still fences: %v", err)
	}
	e.Ancestors = nil
}

// A consultant and the personal agents of its Hub mail each other through
// both gates: its summary to its opener, a second personal agent's question
// and its reply. Sibling consultants and a worker stay refused, new sends to
// a closed consultant are refused, and what it sent before its close stays
// drainable. Nothing reaches the Hub's inbox or a link.
func TestConsultMail(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	// A second personal agent of the Hub, in another tab of its session.
	hookAs(t, e, term, "block:b", "s2", "", HookInput{})
	second, _, _ := e.agentAt("block:b")
	if second.Role != core.PersonalRole {
		t.Fatalf("second personal: %+v", second)
	}
	one, two := openConsult(t, e, personal, "one"), openConsult(t, e, personal, "two")
	c1, _ := startConsult(t, &e, term, one, "c1")
	c2, _ := startConsult(t, &e, term, two, "c2")
	key, _ := e.hubOfSession("session:s")
	inboxBefore, _ := e.Store.HubInbox(string(key))
	linksBefore, _ := e.Store.Links()
	admitted := func(h core.Handle, want int) []string {
		t.Helper()
		kept, err := e.admit(ctx, recordNamed(t, e, h))
		if err != nil || len(kept) != want {
			t.Fatalf("%s admitted %v %v, want %d", h, kept, err, want)
		}
		return kept
	}
	refused := func(err error) bool { return errors.Is(err, ErrRefused) }

	sum, err := managedSend(t, e, one.Block, "send", "--to", string(personal.Agent.Handle), "--kind", "status", "--subject", "summary", "--body", "the decision")
	if err != nil {
		t.Fatalf("summary to the opener: %v", err)
	}
	admitted(personal.Agent.Handle, 1)
	q, err := managedSend(t, e, "block:b", "send", "--to", string(c1.Handle), "--kind", "question", "--subject", "why", "--body", "why so?")
	if err != nil {
		t.Fatalf("a second personal agent asks: %v", err)
	}
	if kept := admitted(c1.Handle, 1); kept[0] != q["id"] {
		t.Fatalf("the consultant kept %v", kept)
	}
	if _, err := managedSend(t, e, one.Block, "reply", "--id", q["id"].(string), "--body", "because"); err != nil {
		t.Fatalf("the consultant replies: %v", err)
	}
	admitted(second.Handle, 1)
	// Siblings and a worker.
	if _, err := managedSend(t, e, one.Block, "send", "--to", string(c2.Handle), "--subject", "s", "--body", "b"); !refused(err) {
		t.Errorf("consultant to consultant: %v", err)
	}
	put(t, e, seed{Handle: "codex-30", Kind: core.Codex, Role: "implementer", SessionID: "session:e", AgentPID: os.Getpid()})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-30"); err != nil {
		t.Fatal(err)
	}
	if _, err := managedSend(t, e, one.Block, "send", "--to", "codex-30", "--subject", "s", "--body", "b"); !refused(err) {
		t.Errorf("consultant to a worker: %v", err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), string(c2.Handle)); len(ids) != 0 {
		t.Errorf("the sibling got mail %v", ids)
	}
	// Last send, close, first drain.
	last, err := managedSend(t, e, one.Block, "send", "--to", string(personal.Agent.Handle), "--subject", "final", "--body", "last word")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseConsult(ctx, personal, one.Block, true, false); err != nil {
		t.Fatal(err)
	}
	if kept := admitted(personal.Agent.Handle, 2); !slices.Contains(kept, last["id"].(string)) || !slices.Contains(kept, sum["id"].(string)) {
		t.Fatalf("pre-close mail not drainable after close: %v", kept)
	}
	if _, err := managedSend(t, e, "block:a", "send", "--to", string(c1.Handle), "--subject", "s", "--body", "still there?"); !refused(err) {
		t.Errorf("a new send to a closed consultant: %v", err)
	}
	inboxAfter, _ := e.Store.HubInbox(string(key))
	linksAfter, _ := e.Store.Links()
	if len(inboxAfter) != len(inboxBefore) || len(linksAfter) != len(linksBefore) {
		t.Errorf("a consult touched the Hub inbox (%d -> %d) or links (%d -> %d)", len(inboxBefore), len(inboxAfter), len(linksBefore), len(linksAfter))
	}
	if strings.Contains(core.SessionNotice(c1.Handle, core.ConsultantRole, "/x/rex-amq-adapter", 0), "skill show peers") {
		t.Error("a consultant is pointed at starting peers")
	}
}
