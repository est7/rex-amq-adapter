package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/fault"
	"github.com/est7/rex-amq-adapter/internal/rex"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// Hub L2 consult: the Operator opens a consultant in a tab of a live Hub
// session, beside the personal agents, lists the Hub's consults, and closes
// one by its block. Each consult is one launch with one receipt
// (store.ConsultReceipt): no Rex session is made, none is killed, and
// nothing of an Epic is touched. Closing the tab or the harness exiting
// ends it too; agent collect retires its lease and waker, and consult list
// shows it exited.

// ConsultRequest is a consult open.
type ConsultRequest struct {
	Name    string
	Cwd     string
	Harness string
	Asked   string
	Brief   string
	// Hub and Session pick the host for a caller in no Hub session.
	Hub, Session string
	OpID         string
	DryRun       bool
}

// ConsultResult is what consult open reports.
type ConsultResult struct {
	SessionID   string      `json:"session_id"`
	Window      string      `json:"window,omitempty"`
	Block       string      `json:"block,omitempty"`
	Handle      core.Handle `json:"handle,omitempty"`
	OwnerHandle core.Handle `json:"owner_handle,omitempty"`
	Harness     core.Kind   `json:"harness"`
	Cwd         string      `json:"cwd"`
	Status      string      `json:"status"`
	OpID        string      `json:"op_id,omitempty"`
	Replayed    bool        `json:"replayed"`
	PassedOver  []string    `json:"passed_over,omitempty"`
	DryRun      bool        `json:"dry_run,omitempty"`
	receipt     string
}

// Receipt is the launch receipt's id, for awaiting its adoption.
func (r ConsultResult) Receipt() string { return r.receipt }

// Statuses of a consult (ConsultResult.Status, ConsultEntry.Status).
const (
	ConsultLaunched  = "launched" // its tab opened, no adoption yet
	ConsultAdopted   = "adopted"
	ConsultUnbound   = "unbound" // Rex's reply to the launch was lost
	ConsultWouldOpen = "would_open"
)

// consultIdentity is what makes two consult opens under one op id the same
// request.
type consultIdentity struct {
	Name, Cwd, Harness, Asked, Brief, Hub, Session string
}

// consultHost is the live Hub session a consult opens in.
type consultHost struct {
	server, session string
	hub             core.HubKey
	opener          *agent // a personal agent that opened it; nil for an outside Operator
}

// ErrNoHubSession is consult open with no live Hub session to open in.
var ErrNoHubSession = errors.New("no live Hub session")

// OpenConsult opens a consultant for op.
func (e Env) OpenConsult(ctx context.Context, op Operator, r ConsultRequest) (ConsultResult, error) {
	if err := ValidOpID(r.OpID); err != nil {
		return ConsultResult{}, err
	}
	if strings.TrimSpace(r.Asked) == "" {
		return ConsultResult{}, fmt.Errorf("%w: consult open needs --asked, the user's own words", ErrUsage)
	}
	if r.Brief == "" {
		r.Brief = r.Asked
	}
	hash := requestHash(consultIdentity{r.Name, r.Cwd, r.Harness, r.Asked, r.Brief, r.Hub, r.Session})
	if r.OpID != "" && !r.DryRun {
		unlock, err := e.Store.LockConsultOp(ctx, r.OpID)
		if err != nil {
			return ConsultResult{}, err
		}
		defer unlock()
	}
	host, err := e.consultHost(ctx, op, r)
	if err != nil {
		return ConsultResult{}, err
	}
	if prev, ok, err := e.Store.ConsultByOp(r.OpID); err != nil {
		return ConsultResult{}, err
	} else if ok {
		return e.replayConsult(ctx, host, prev, hash)
	}
	cwd := r.Cwd
	if cwd == "" {
		cwd = host.hub.Dir()
	}
	if cwd, err = resolvedDir(cwd); err != nil {
		return ConsultResult{}, fmt.Errorf("%w: --cwd %s: %v", ErrUsage, r.Cwd, err)
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return ConsultResult{}, fmt.Errorf("%w: --cwd %s is not a directory", ErrUsage, cwd)
	}
	e.preview = r.DryRun // the trust preflight then only reads
	kind, passed, err := e.consultHarness(ctx, cwd, r.Harness)
	if err != nil {
		return ConsultResult{}, err
	}
	res := ConsultResult{SessionID: host.session, Harness: kind, Cwd: cwd, OpID: r.OpID, PassedOver: passed}
	if host.opener != nil {
		res.OwnerHandle = host.opener.Handle
	}
	if r.DryRun {
		res.Status, res.DryRun = ConsultWouldOpen, true
		return res, nil
	}
	id, err := newToken()
	if err != nil {
		return res, err
	}
	rcpt := store.ConsultReceipt{ID: id, OpID: r.OpID, RequestHash: hash, State: store.ConsultPending, Server: host.server, SessionID: host.session, Hub: host.hub,
		Harness: kind, Cwd: cwd, Name: r.Name, OpenedAt: e.Now().UTC()}
	if host.opener != nil {
		rcpt.Opener = host.opener.Handle
	}
	route, err := e.route(cwd, core.ConsultantRole)
	if err != nil {
		return res, err
	}
	argv := e.consultCommand(rcpt, kind, r.Brief, route.Launch(kind))
	label := core.ConsultantRole + " | " + core.Task(r.Name)
	window, block, err := e.launchConsult(ctx, rcpt, label, argv)
	res.receipt = id
	if err != nil {
		return res, err
	}
	res.Window, res.Block, res.Status = window, block, ConsultLaunched
	return res, nil
}

// launchConsult persists the receipt pending, asks Rex for its tab, and
// binds the reply, under the receipt's own lock (no global lock is held
// across Rex). A lost reply leaves the receipt pending for good: its tab
// may exist and nothing can tell which, so it fails closed.
func (e Env) launchConsult(ctx context.Context, rcpt store.ConsultReceipt, label string, argv []string) (window, block string, err error) {
	unlock, err := e.Store.LockConsult(ctx, rcpt.ID)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	if err := e.Store.PutConsult(rcpt); err != nil {
		return "", "", err
	}
	window, block, err = e.Rex.NewWindow(ctx, rcpt.SessionID, label, label, rcpt.Cwd, argv)
	if err != nil {
		return "", "", fmt.Errorf("Rex did not confirm the consult's tab (%w); the launch stays unbound and is never bound to a tab by guess: look for a %q tab in the Hub session and close it there", err, label)
	}
	rcpt.State, rcpt.Window, rcpt.Block = store.ConsultBound, window, block
	if err := e.Store.PutConsult(rcpt); err != nil {
		return window, block, fmt.Errorf("the consult's tab %s opened, but its receipt could not record it (%w); the launch stays unbound", block, err)
	}
	if err := e.Store.PutTab(store.Tab{WindowID: window, SessionID: rcpt.SessionID, Mode: core.WindowAuto, LastLabel: label}); err != nil {
		fmt.Fprintf(Diagnostics, "record the tab %s: %v\n", window, err)
	}
	return window, block, nil
}

// consultCommand is the tab's command: the bootstrap, bound to the receipt,
// executing the harness's ordinary interactive form with its native
// approvals (no skip-permissions, no auto mode) and the folder trust the
// gate grants.
func (e Env) consultCommand(rcpt store.ConsultReceipt, kind core.Kind, brief string, l core.Launch) []string {
	harness := l.Args(kind, consultStart(kind, e.consultBrief(rcpt, brief)))
	harness = e.trustGate().Args(rcpt.Cwd, harness)
	cmd := withUnattendedEnv(withLaunchEnv(l, append([]string{e.SelfBin, "__internal", "consult-exec", rcpt.ID, "--"}, harness...)))
	return append([]string{"env", ConsultEnv + "=" + rcpt.ID}, cmd[1:]...)
}

// consultStart is kind's interactive start with brief as its first prompt.
func consultStart(kind core.Kind, brief string) []string {
	switch kind {
	case core.Claude:
		return []string{"claude", "--", brief}
	case core.Codex:
		return []string{"codex", "--no-daemon", "--", brief}
	case core.Agy:
		return []string{"agy", "-i", brief}
	case core.Pi:
		return []string{"pi", "--", brief}
	}
	return nil
}

// consultBrief is the consultant's first prompt: the user's question and
// where its conclusion goes.
func (e Env) consultBrief(rcpt store.ConsultReceipt, brief string) string {
	to := "No personal agent opened this consult: say so at the start, and keep your findings in this pane until a personal agent of the Hub asks you by mail."
	if rcpt.Opener != "" {
		to = fmt.Sprintf("The personal agent %s opened this consult. When the user concludes, or asks you to carry the findings forward, send %s one actionable summary with `%s mail send --to %s --kind status --subject \"…\" --body \"…\"`.", rcpt.Opener, rcpt.Opener, e.SelfBin, rcpt.Opener)
	}
	return brief + "\n\nYou are a consultant in a tab of the user's Hub: answer the user in this pane, read-only. " + to
}

// consultHarness is the harness a consult runs: --harness, else the first
// of the consultant role's routing that is installed and passes the
// preflight; passed names each one passed over.
func (e Env) consultHarness(ctx context.Context, cwd, flag string) (core.Kind, []string, error) {
	if flag != "" {
		kind, err := core.ParseKind(flag)
		if err != nil {
			return "", nil, fmt.Errorf("%w: --harness %s", ErrUsage, flag)
		}
		if refusal, err := e.preflight(ctx, cwd, kind); err != nil {
			return "", nil, err
		} else if refusal != "" {
			return "", nil, consultTrustRefusal(refusal)
		}
		return kind, nil, nil
	}
	route, err := e.route(cwd, core.ConsultantRole)
	if err != nil {
		return "", nil, err
	}
	kind, passed, refusal, err := e.pickHarness(ctx, cwd, route.Harnesses, true)
	if err != nil {
		return "", passed, err
	}
	if refusal != "" {
		return "", passed, consultTrustRefusal(refusal)
	}
	return kind, passed, nil
}

// consultTrustRefusal is a preflight refusal as consult open's error: an
// untrusted folder or unapproved hooks (exit 3), else a usage error.
func consultTrustRefusal(refusal string) error {
	switch {
	case strings.Contains(refusal, "unapproved_hooks"), strings.Contains(refusal, "hooks"):
		return fault.New(fault.UnapprovedHooks, "%s", refusal)
	case strings.Contains(refusal, "trust"):
		return fault.New(fault.UntrustedFolder, "%s", refusal)
	}
	return fault.New(fault.FailedPrecondition, "%s", refusal)
}

// consultHost picks the live Hub session for op: a personal agent's own; a
// shell in a verified Hub session's; else --session, or the unique live Hub
// session of --hub (or the default Hub) on this server. None is exit 4
// (no_hub_session), several exit 5 with the candidates; nothing is created.
func (e Env) consultHost(ctx context.Context, op Operator, r ConsultRequest) (consultHost, error) {
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return consultHost{}, err
	}
	server := srv.Endpoint
	if op.Agent != nil && op.Personal() {
		p, ok, err := e.Store.SessionPolicy(op.Agent.SessionID)
		if err != nil {
			return consultHost{}, err
		}
		if !ok || !p.Hub() {
			return consultHost{}, noHubSession("the personal agent %s runs in no Hub session", op.Agent.Handle)
		}
		a := *op.Agent
		return consultHost{server: op.Agent.Server, session: op.Agent.SessionID, hub: p.HubKey, opener: &a}, nil
	}
	if op.Agent == nil && op.Loc.Block != "" && r.Session == "" {
		if blk, err := e.Rex.InspectBlock(ctx, op.Loc.Block); err == nil && blk.SessionID != "" {
			if p, ok, err := e.Store.SessionPolicy(blk.SessionID); err != nil {
				return consultHost{}, err
			} else if ok && p.Hub() {
				return consultHost{server: server, session: blk.SessionID, hub: p.HubKey}, nil
			}
		}
	}
	dir, err := hubFlagDir(r.Hub)
	if err != nil {
		return consultHost{}, err
	}
	if dir == "" {
		if dir, err = e.defaultHubDir(); err != nil {
			return consultHost{}, err
		}
	}
	key := core.NewHubKey(server, dir)
	live, err := e.Rex.ListSessions(ctx)
	if err != nil {
		return consultHost{}, err
	}
	var cands []string
	for _, id := range live {
		p, ok, err := e.Store.SessionPolicy(id)
		if err != nil {
			return consultHost{}, err
		}
		if ok && p.Hub() && (r.Session != "" || p.HubKey == key) {
			if r.Session == "" || id == r.Session {
				cands = append(cands, id)
			}
		}
	}
	switch {
	case len(cands) == 0 && r.Session != "":
		return consultHost{}, noHubSession("Rex session %s is not a live Hub session", r.Session)
	case len(cands) == 0:
		return consultHost{}, noHubSession("no live Hub session of %s on %s; open the Hub's personal agent first, or name one with --session", dir, server)
	case len(cands) > 1:
		slices.Sort(cands)
		return consultHost{}, fault.New(fault.Conflict, "%d live Hub sessions of %s: name one with --session", len(cands), dir).With("reason", "several_hub_sessions").With("candidates", cands)
	}
	p, _, _ := e.Store.SessionPolicy(cands[0])
	return consultHost{server: server, session: cands[0], hub: p.HubKey}, nil
}

func noHubSession(format string, a ...any) error {
	return fault.New(fault.NotFound, format, a...).WithCause(ErrNoHubSession).With("reason", "no_hub_session").With("kind", "session").
		WithHint("consult open never creates a Hub session: the user starts the Hub's personal agent first")
}

// replayConsult answers an op id already used, for a caller whose host is
// host: the same request replays the launch's outcome (even closed);
// another request, or one of another host, under it is exit 5; a launch
// Rex never confirmed fails closed (exit 5, uncertain_binding).
func (e Env) replayConsult(ctx context.Context, host consultHost, prev store.ConsultReceipt, hash string) (ConsultResult, error) {
	if prev.RequestHash != hash || prev.SessionID != host.session || prev.Server != host.server {
		return ConsultResult{}, fault.New(fault.Conflict, "op id %q names another consult request", prev.OpID).With("reason", "op_id_reused")
	}
	if !prev.Bound() {
		return ConsultResult{}, fault.New(fault.Conflict, "op id %q's launch never got Rex's confirmation, so its tab cannot be told; nothing was opened again", prev.OpID).With("reason", "uncertain_binding")
	}
	res := e.consultResult(ctx, prev)
	res.Replayed = true
	return res, nil
}

// consultResult is rcpt as open reports it.
func (e Env) consultResult(ctx context.Context, rcpt store.ConsultReceipt) ConsultResult {
	return ConsultResult{SessionID: rcpt.SessionID, Window: rcpt.Window, Block: rcpt.Block, Handle: rcpt.Handle, OwnerHandle: rcpt.Opener,
		Harness: rcpt.Harness, Cwd: rcpt.Cwd, Status: e.consultStatus(ctx, rcpt), OpID: rcpt.OpID, receipt: rcpt.ID}
}

// consultStatus is how rcpt stands now.
func (e Env) consultStatus(ctx context.Context, rcpt store.ConsultReceipt) string {
	switch {
	case !rcpt.Open():
		return rcpt.Closed
	case !rcpt.Bound():
		return ConsultUnbound
	case rcpt.Handle != "":
		if rec, ok, err := e.agentOf(rcpt.Handle); err == nil && ok && rec.Live() && rec.BlockID == rcpt.Block {
			return ConsultAdopted
		}
		return store.ConsultExited
	}
	if _, _, err := e.Rex.Foreground(ctx, rcpt.Block); errors.Is(err, rex.ErrNotFound) {
		return store.ConsultExited
	}
	return ConsultLaunched
}

// AwaitConsult waits for the consult's adoption: adopted only when this
// launch's receipt names its consultant, live in its block.
func (e Env) AwaitConsult(ctx context.Context, res ConsultResult) (ConsultResult, core.Startup, error) {
	s, err := e.AwaitStartup(ctx, res.Block)
	if err != nil {
		return res, s, err
	}
	rcpt, ok, err := e.Store.Consult(res.receipt)
	if err != nil || !ok {
		return res, s, err
	}
	res.Handle, res.Status = rcpt.Handle, e.consultStatus(ctx, rcpt)
	if res.Status != ConsultAdopted && s.Handle != "" {
		s.Status = "not_the_consult"
	}
	return res, s, nil
}

// ConsultEntry is one consult as consult list shows it.
type ConsultEntry struct {
	Name     string      `json:"name"`
	Block    string      `json:"block"`
	Window   string      `json:"window,omitempty"`
	Session  string      `json:"session_id"`
	Handle   core.Handle `json:"handle,omitempty"`
	Owner    core.Handle `json:"owner_handle,omitempty"`
	Harness  core.Kind   `json:"harness"`
	Cwd      string      `json:"cwd"`
	Status   string      `json:"status"`
	OpID     string      `json:"op_id,omitempty"`
	OpenedAt time.Time   `json:"opened_at"`
	ClosedAt time.Time   `json:"closed_at,omitzero"`
}

// ListConsults lists the consults of op's Hub: open ones, and with closed
// also the ended ones.
func (e Env) ListConsults(ctx context.Context, op Operator, hubFlag string, closed bool) ([]ConsultEntry, error) {
	scope, err := e.operatorScope(ctx, op, hubFlag)
	if err != nil {
		return nil, err
	}
	rs, err := e.Store.Consults()
	if err != nil {
		return nil, err
	}
	out := []ConsultEntry{}
	for _, r := range rs {
		if !scope.holds(r) {
			continue
		}
		st := e.consultStatus(ctx, r)
		if !closed && (st == store.ConsultClosed || st == store.ConsultExited) {
			continue
		}
		out = append(out, ConsultEntry{Name: r.Name, Block: r.Block, Window: r.Window, Session: r.SessionID, Handle: r.Handle, Owner: r.Opener,
			Harness: r.Harness, Cwd: r.Cwd, Status: st, OpID: r.OpID, OpenedAt: r.OpenedAt, ClosedAt: r.ClosedAt})
	}
	return out, nil
}

// consultScope is whose consults an Operator reads and closes: those of a
// Hub, or for a personal agent of a Hub session with no key, those of its
// own session.
type consultScope struct {
	hub     core.HubKey
	session string
}

func (s consultScope) holds(r store.ConsultReceipt) bool {
	return r.Hub == s.hub && (s.hub != "" || r.SessionID == s.session)
}

// operatorScope is op's consult scope (operatorHub).
func (e Env) operatorScope(ctx context.Context, op Operator, hubFlag string) (consultScope, error) {
	key, err := e.operatorHub(ctx, op, hubFlag)
	s := consultScope{hub: key}
	if op.Personal() {
		s.session = op.Agent.SessionID
	}
	return s, err
}

// operatorHub is the Hub op reads: a personal agent's own, else --hub's,
// else the default Hub, on this server.
func (e Env) operatorHub(ctx context.Context, op Operator, hubFlag string) (core.HubKey, error) {
	if op.Personal() {
		return e.hubOfSession(op.Agent.SessionID)
	}
	dir, err := hubFlagDir(hubFlag)
	if err != nil {
		return "", err
	}
	if dir == "" {
		if dir, err = e.defaultHubDir(); err != nil {
			return "", err
		}
	}
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return "", err
	}
	return core.NewHubKey(srv.Endpoint, dir), nil
}

// ConsultCloseResult is what consult close did.
type ConsultCloseResult struct {
	Block   string      `json:"block"`
	Handle  core.Handle `json:"handle,omitempty"`
	Action  string      `json:"action"` // closed, already_closed, exited
	Pane    string      `json:"pane,omitempty"`
	DryRun  bool        `json:"dry_run,omitempty"`
	Session string      `json:"session_id"`
}

// CloseConsult closes the consult whose tab is block, for op, in this
// order: it checks the block's binding (a receipt Rex confirmed for it, of
// op's scope, the block still alone in that tab of that session, and the
// consult's own bootstrap process in its foreground), then activity
// (unless force), then asks Rex to close that block alone; only once the
// block is gone does it depart the consultant and stamp the receipt. A
// refused or failed close changes nothing: the consultant keeps running,
// adopted. Every step is idempotent, so a retry finishes a close that
// stopped halfway. No global lock is held across Rex.
func (e Env) CloseConsult(ctx context.Context, op Operator, block string, force, dry bool) (ConsultCloseResult, error) {
	res := ConsultCloseResult{Block: block}
	rcpt, err := e.consultOfBlock(ctx, op, block)
	if err != nil {
		return res, err
	}
	res.Handle, res.Session = rcpt.Handle, rcpt.SessionID
	unlock, err := e.Store.LockConsult(ctx, rcpt.ID)
	if err != nil {
		return res, err
	}
	defer unlock()
	if rcpt, _, err = e.Store.Consult(rcpt.ID); err != nil {
		return res, err
	}
	if !rcpt.Open() {
		res.Action = "already_" + rcpt.Closed
		return res, e.finishConsult(ctx, rcpt, rcpt.Closed)
	}
	gone, err := e.consultBindingHolds(ctx, rcpt, force)
	if err != nil {
		return res, err
	}
	if dry {
		res.Action, res.DryRun = "closed", true
		if gone {
			res.Action = "exited"
		}
		return res, nil
	}
	how := store.ConsultExited
	if !gone {
		cctx, cancel := context.WithTimeout(ctx, retireRexFor)
		cerr := e.Rex.CloseBlock(cctx, block)
		cancel()
		switch {
		case cerr == nil:
			res.Pane, how = PaneClosed, store.ConsultClosed
		case errors.Is(cerr, rex.ErrNotFound):
			res.Pane = PaneGone
		default:
			return res, fmt.Errorf("the consult's tab did not close (%w); nothing changed, and the consultant still runs: run consult close again", cerr)
		}
		if _, err := e.Rex.InspectBlock(ctx, block); err == nil {
			return res, fmt.Errorf("Rex reported the consult's block %s closed, yet it is still there; nothing changed: run consult close again", block)
		} else if !errors.Is(err, rex.ErrNotFound) {
			return res, fmt.Errorf("the consult's block %s may still be open (%w); its consultant was not departed: run consult close again", block, err)
		}
	}
	res.Action = "closed"
	if how == store.ConsultExited && res.Pane == "" {
		res.Action = "exited"
	}
	return res, e.finishConsult(ctx, rcpt, how)
}

// consultOfBlock is the receipt Rex confirmed for block, of op's scope: a
// personal agent's own Hub (or, with no Hub key, its session); for an
// outside Operator, any Hub session of this server.
func (e Env) consultOfBlock(ctx context.Context, op Operator, block string) (store.ConsultReceipt, error) {
	rs, err := e.Store.Consults()
	if err != nil {
		return store.ConsultReceipt{}, err
	}
	i := slices.IndexFunc(rs, func(r store.ConsultReceipt) bool { return block != "" && r.Bound() && r.Block == block })
	notFound := fault.New(fault.NotFound, "no consult runs in block %s (`rex-amq-adapter consult list` lists them)", block).With("kind", "block")
	if i < 0 {
		return store.ConsultReceipt{}, notFound
	}
	r := rs[i]
	if op.Personal() {
		scope, err := e.operatorScope(ctx, op, "")
		if err != nil {
			return r, err
		}
		if !scope.holds(r) {
			return r, notFound
		}
		return r, nil
	}
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return r, err
	}
	if r.Server != srv.Endpoint {
		return r, notFound
	}
	return r, nil
}

// consultBindingHolds checks, with Rex, that rcpt's block may be closed:
// gone already (gone true: the consult ended on its own), or still in the
// tab it was opened in, alone there, running the consult's own bootstrap
// process, and at rest unless force. Anything Rex cannot confirm refuses.
func (e Env) consultBindingHolds(ctx context.Context, rcpt store.ConsultReceipt, force bool) (gone bool, err error) {
	blk, err := e.Rex.InspectBlock(ctx, rcpt.Block)
	if errors.Is(err, rex.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if blk.SessionID != rcpt.SessionID || blk.WindowID != rcpt.Window {
		return false, consultMoved("its block moved out of the tab it was opened in (now %s in %s)", blk.WindowID, blk.SessionID)
	}
	blocks, err := e.Rex.ListBlocks(ctx, rcpt.SessionID)
	if err != nil {
		return false, fmt.Errorf("the tab of the consult cannot be read (%w), so it is not closed", err)
	}
	for _, b := range blocks {
		if b.WindowID == rcpt.Window && b.ID != rcpt.Block {
			return false, consultMoved("its tab holds another pane now (%s)", b.ID)
		}
	}
	fg, ok, err := e.Rex.Foreground(ctx, rcpt.Block)
	if err != nil {
		return false, err
	}
	if rcpt.Process.PID == 0 {
		return false, consultMoved("its harness never bound its process to the launch (its bootstrap did not run), so what its tab shows is unproven: close the tab yourself once you see it is the consult's")
	}
	if !ok || fg.PID != rcpt.Process.PID || !sameStartStrict(rcpt.Process) {
		return false, consultMoved("its tab's foreground is no longer the consult's process")
	}
	if force {
		return false, nil
	}
	var rec *agent
	name := rcpt.Name
	if rcpt.Handle != "" {
		if r, ok, err := e.agentOf(rcpt.Handle); err != nil {
			return false, err
		} else if ok && r.Live() && r.BlockID == rcpt.Block {
			rec, name = &r, string(r.Handle)
		}
	}
	why, err := e.unrestIn(ctx, e.Rex, rec, rcpt.Block, name)
	if err != nil {
		return false, err
	}
	if why != "" {
		return false, fault.New(fault.Busy, "%s: the consultant is not at rest (%s); wait for it to finish", ErrRefused, why).
			WithCause(ErrRefused).With("reason", "not_at_rest").
			WithHint("--force closes it anyway; use it only when the user says to close it while it works").
			WithNext("rex-amq-adapter consult close " + rcpt.Block + " --force")
	}
	return false, nil
}

// finishConsult ends rcpt, whose block is gone: it departs its consultant
// (only one still live in that block), finishes the departure, and stamps
// the receipt how; a retry after any failure does what is left.
func (e Env) finishConsult(ctx context.Context, rcpt store.ConsultReceipt, how string) error {
	var errs []error
	if rcpt.Handle != "" {
		if err := e.departConsultant(ctx, rcpt); err != nil {
			errs = append(errs, err)
		}
	}
	if rcpt.Open() {
		rcpt.ClosedAt, rcpt.Closed = e.Now().UTC(), how
		if err := e.Store.PutConsult(rcpt); err != nil {
			errs = append(errs, fmt.Errorf("stamp the consult's receipt closed: %w", err))
		}
	}
	return errors.Join(errs...)
}

// departConsultant departs rcpt's consultant as retired when it is still
// live in rcpt's block, and finishes its departure, which a retry or
// collection finishes too.
func (e Env) departConsultant(ctx context.Context, rcpt store.ConsultReceipt) error {
	left, err := func() (agent, error) {
		unlock, err := e.Store.LockLifecycle(ctx)
		if err != nil {
			return agent{}, err
		}
		defer unlock()
		rec, ok, err := e.agentOf(rcpt.Handle)
		if err != nil || !ok {
			return agent{}, err
		}
		if !rec.Live() {
			return rec, nil
		}
		if rec.BlockID != rcpt.Block || rec.Role != core.ConsultantRole {
			return agent{}, nil
		}
		return e.departQuietly(rec, store.DepartRetired)
	}()
	if err != nil {
		return fmt.Errorf("depart %s: %w", rcpt.Handle, err)
	}
	if left.Handle == "" {
		return nil
	}
	err = e.finishQuietly(ctx, []agent{left})
	if rep, rerr := e.retireRoster(ctx, []core.Handle{rcpt.Handle}, nil); rerr != nil || len(rep.Kept) > 0 {
		fmt.Fprintf(Diagnostics, "retire %s from the roster: kept %v: %v\n", rcpt.Handle, rep.Kept, rerr)
	}
	return err
}

func consultMoved(format string, a ...any) error {
	return fault.New(fault.Conflict, "%s: "+format+"; consult close never closes a tab on an old binding, even with --force", append([]any{ErrRefused}, a...)...).
		WithCause(ErrRefused).With("reason", "binding_changed")
}
