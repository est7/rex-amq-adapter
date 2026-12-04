package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/crew"
	"github.com/est7/rex-amq-adapter/internal/install"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// fakeSlots hands out <root>/slot-NN for each new branch, the same slot for
// a branch it has seen, or fails with err.
type fakeSlots struct {
	mu    sync.Mutex
	root  string
	err   error
	calls []string // repo|branch|from
	slots map[string]string
	next  string // the path a new branch gets, when set
}

func (f *fakeSlots) Assign(_ context.Context, repo, branch, from string) (Slot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, repo+"|"+branch+"|"+from)
	if f.err != nil {
		return Slot{}, f.err
	}
	if p, ok := f.slots[branch]; ok {
		return Slot{Path: p, Branch: branch}, nil
	}
	if f.slots == nil {
		f.slots = map[string]string{}
	}
	p := filepath.Join(f.root, "slot-0"+string(rune('1'+len(f.slots))))
	if f.next != "" {
		p = f.next
	}
	if err := os.MkdirAll(p, 0o700); err != nil {
		return Slot{}, err
	}
	f.slots[branch] = p
	return Slot{Path: p, Branch: branch, CreatedBranch: true}, nil
}

// gitCommitted makes dir a git repository with one commit.
func gitCommitted(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// worktreeWorld is openEpicWorld whose goal directory is a git repository,
// with a fake git-slot whose slots the lead's harnesses trust.
func worktreeWorld(t *testing.T) (Env, *fakeTerm, Location, string, *fakeSlots) {
	t.Helper()
	e, term, loc, goal := openEpicWorld(t)
	gitCommitted(t, filepath.Dir(goal))
	slots := &fakeSlots{root: physical(t, t.TempDir())}
	e.Slots = slots
	for i := 1; i <= 3; i++ {
		_ = os.MkdirAll(filepath.Join(slots.root, "slot-0"+string(rune('0'+i))), 0o700)
	}
	trustAgy(t, e, physical(t, filepath.Dir(goal)), filepath.Join(slots.root, "slot-01"), filepath.Join(slots.root, "slot-02"))
	// Claude looks no higher than a repository's top for its trust.
	if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), physical(t, filepath.Dir(goal))); err != nil {
		t.Fatal(err)
	}
	return e, term, loc, goal, slots
}

// A delivery Epic in a git repository starts its lead in a worktree
// git-slot allocated for it, on a branch of the Epic's cut from HEAD, and
// says so in its result, its op record, and the lead's brief; the Epic's
// recorded dir stays the main checkout. A retry under its op id reports the
// same worktree and allocates nothing more.
func TestADeliveryEpicsLeadStartsInItsWorktree(t *testing.T) {
	e, term, loc, goal, slots := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	req := EpicRequest{Name: "Login revamp!", Dir: repo, Goal: goal, OpID: "me:board:epic-wt#open"}
	res, err := openWithin(e, loc, req, time.Second)
	if res.SessionID == "" {
		t.Fatalf("open: %+v %v", res, err)
	}
	if res.Worktree == nil || res.NoWorktree != "" || !strings.HasPrefix(res.Worktree.Branch, "epic/login-revamp-") || res.Worktree.Dir != filepath.Join(slots.root, "slot-01") {
		t.Fatalf("the result's worktree %+v (no_worktree %q)", res.Worktree, res.NoWorktree)
	}
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(slots.calls) != 1 || slots.calls[0] != repo+"|"+res.Worktree.Branch+"|"+strings.TrimSpace(string(head)) {
		t.Fatalf("git-slot was asked %q", slots.calls)
	}
	panes := term.sessions_[0].panes
	if len(panes) != 1 || panes[0].Dir != res.Worktree.Dir {
		t.Fatalf("the lead's pane starts in %+v, want %s", panes, res.Worktree.Dir)
	}
	cmd := strings.Join(panes[0].Command, " ")
	if !strings.Contains(cmd, "You start in "+res.Worktree.Dir) || !strings.Contains(cmd, res.Worktree.Branch) {
		t.Errorf("the lead's brief does not name its worktree: %s", cmd)
	}
	if lc, ok, _ := e.Store.EpicLifecycle(res.SessionID); !ok || lc.Dir != repo {
		t.Errorf("the lifecycle's dir %q, want the main checkout %s", lc.Dir, repo)
	}
	op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if op.WorktreeDir != res.Worktree.Dir || op.WorktreeBranch != res.Worktree.Branch {
		t.Fatalf("the op record %+v", op)
	}
	adoptPane(t, e, res.Lead.Block, "claude-02", implementerRole)
	again, err := openWithin(e, loc, req, time.Second)
	if err != nil || !again.Replayed || again.Worktree == nil || *again.Worktree != *res.Worktree || len(term.sessions_) != 1 || len(slots.calls) != 1 {
		t.Fatalf("the retry %+v %v; sessions %d, git-slot calls %d", again, err, len(term.sessions_), len(slots.calls))
	}
}

// No worktree is taken for a design Epic, a directory outside git, or with
// no git-slot: the lead starts in the Epic's dir, and the result says why,
// never a worktree; a delivery lead is told it starts in the checkout
// itself, and why, so it takes a worktree of its own.
func TestAnEpicWithoutAWorktreeSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name, crew, why string
		git, slots      bool
	}{
		{"design", designCrew, noWorktreeDesign, true, true},
		{"not git", "", noWorktreeNoGit, false, true},
		{"no git-slot", "", noWorktreeNoSlot, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			dir := physical(t, filepath.Dir(goal))
			e.Crews = crew.Load
			if c.git {
				gitCommitted(t, dir)
				// Claude looks for its trust no higher than a repository's top.
				if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), dir); err != nil {
					t.Fatal(err)
				}
			}
			slots := &fakeSlots{root: t.TempDir()}
			if c.slots {
				e.Slots = slots
			}
			res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: dir, Goal: goal, Crew: c.crew, Asked: "go"}, time.Second)
			if res.SessionID == "" || res.Worktree != nil || res.NoWorktree != c.why || len(slots.calls) != 0 {
				t.Fatalf("%+v (%v); git-slot calls %q", res, err, slots.calls)
			}
			p := term.sessions_[0].panes[0]
			brief := strings.Join(p.Command, " ")
			// Only a git checkout left without a slot is told to keep its
			// branch clear; outside git there is no branch to cut.
			checkout := "You start in " + dir + ", the repository's checkout itself: no worktree was allocated for this Epic (" + c.why + "). Leave its branch and changes alone"
			bare := "You start in " + dir + ": no worktree was allocated for this Epic (" + c.why + ")."
			told := map[string]bool{noWorktreeDesign: false, noWorktreeNoGit: strings.HasSuffix(brief, bare), noWorktreeNoSlot: strings.Contains(brief, checkout)}[c.why]
			wrong := c.why != noWorktreeNoSlot && strings.Contains(brief, "Slice branches") || c.why == noWorktreeDesign && strings.Contains(brief, "You start in ")
			if p.Dir != dir || told != (c.crew != designCrew) || wrong || strings.Contains(brief, "a worktree on branch") || strings.Contains(brief, "in your worktree") {
				t.Fatalf("the lead's pane %+v", p)
			}
		})
	}
}

// A git-slot refusal (a hook awaiting approval, a full pool) stops the open
// before any session exists, naming git-slot's reason.
func TestAGitSlotRefusalStopsTheOpen(t *testing.T) {
	e, term, loc, goal, slots := worktreeWorld(t)
	slots.err = &SlotError{Code: "hook_unapproved", Message: "a project hook awaits approval", Hint: "git-slot hook approve --confirm abc"}
	_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go"}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "hook_unapproved") || !strings.Contains(err.Error(), "git-slot hook approve") || len(term.sessions_) != 0 {
		t.Fatalf("open on a refusal: %v; sessions %d", err, len(term.sessions_))
	}
}

// The real git-slot gives a slot of the repository on the Epic's branch,
// cut from the commit asked, beside it; the same branch from the same
// commit again, after the main checkout moved on, is the same slot.
func TestGitSlotAssignsAWorktreeOnTheEpicsBranch(t *testing.T) {
	bin, err := exec.LookPath("git-slot")
	if err != nil {
		t.Skip("git-slot is not on PATH")
	}
	repo := physical(t, t.TempDir())
	repo = filepath.Join(repo, "app")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	gitCommitted(t, repo)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	g := GitSlot{Bin: bin}
	head := func(dir, rev string) string {
		out, err := exec.Command("git", "-C", dir, "rev-parse", rev).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	base := head(repo, "HEAD")
	first, err := g.Assign(ctx, repo, "epic/x-0011aabb", base)
	if err != nil {
		t.Fatal(err)
	}
	if !first.CreatedBranch || first.Branch != "epic/x-0011aabb" || head(first.Path, "HEAD") != head(repo, "HEAD") {
		t.Fatalf("the slot %+v", first)
	}
	if out, _ := exec.Command("git", "-C", first.Path, "branch", "--show-current").Output(); strings.TrimSpace(string(out)) != first.Branch {
		t.Fatalf("the slot is on %q", out)
	}
	// The main checkout moves on; the same branch from the same commit is
	// still the same slot.
	if out, err := exec.Command("git", "-C", repo, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "later").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	again, err := g.Assign(ctx, repo, "epic/x-0011aabb", base)
	if err != nil || again.Path != first.Path || again.CreatedBranch {
		t.Fatalf("the same branch again: %+v %v", again, err)
	}
	if _, err := g.Assign(ctx, t.TempDir(), "epic/y-00", "HEAD"); err == nil {
		t.Fatal("a directory outside git got a slot")
	}
}

// A slot is a linked worktree beside the repository: a lead whose user
// trusts only the main checkout starts in it with no folder dialog, while a
// directory that is no worktree of the repository would be refused.
func TestASlotIsTrustedThroughItsMainCheckout(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(map[bool]string{true: "linked worktree", false: "plain directory"}[linked], func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			repo := physical(t, filepath.Dir(goal))
			gitCommitted(t, repo)
			claudeJSON := filepath.Join(e.TranscriptHome, ".claude.json")
			if err := os.Remove(claudeJSON); err != nil {
				t.Fatal(err)
			}
			if _, err := install.TrustClaudeProject(context.Background(), claudeJSON, repo); err != nil {
				t.Fatal(err)
			}
			slot := filepath.Join(physical(t, t.TempDir()), "slot-01")
			if linked {
				if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", "--detach", slot).CombinedOutput(); err != nil {
					t.Fatalf("git worktree add: %v\n%s", err, out)
				}
			} else if err := os.MkdirAll(slot, 0o700); err != nil {
				t.Fatal(err)
			}
			e.Slots = &fakeSlots{root: filepath.Dir(slot), next: slot}
			res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: repo, Goal: goal, OpID: "op-trust"}, time.Second)
			if !linked {
				if err == nil || !strings.Contains(err.Error(), "untrusted") || len(term.sessions_) != 0 {
					t.Fatalf("a plain directory as the slot: %+v %v", res, err)
				}
				return
			}
			if res.SessionID == "" || res.Worktree == nil || res.Worktree.Dir != slot || term.sessions_[0].panes[0].Dir != slot {
				t.Fatalf("the lead in its linked worktree: %+v %v", res, err)
			}
		})
	}
}

// An open the trust gate refuses in the Epic's own directory asks git-slot
// for nothing, so it leaves no slot or branch behind.
func TestARefusedOpenTakesNoSlot(t *testing.T) {
	e, term, loc, goal, slots := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	if err := os.Remove(filepath.Join(e.TranscriptHome, ".claude.json")); err != nil {
		t.Fatal(err)
	}
	_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: repo, Goal: goal, Asked: "go"}, time.Second)
	if err == nil || len(slots.calls) != 0 || len(term.sessions_) != 0 {
		t.Fatalf("an untrusted open: %v; git-slot calls %q; sessions %d", err, slots.calls, len(term.sessions_))
	}
}

// An op's retry asks git-slot for the branch and start commit its first run
// claimed, even after the main checkout's HEAD moved, and takes the slot
// back only because its claim records git-slot making the branch for it. A
// branch of the same name that nothing records this op making is refused,
// with or without an op id.
func TestAnEpicTakesOnlyTheBranchItsOpMade(t *testing.T) {
	e, _, _, goal, slots := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	ctx := context.Background()
	first, _, err := e.openWorktree(ctx, "checkout", "", repo, "op-a")
	if err != nil || first == nil {
		t.Fatalf("first: %+v %v", first, err)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "later").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	again, _, err := e.openWorktree(ctx, "checkout", "", repo, "op-a")
	if err != nil || again == nil || *again != *first || len(slots.calls) != 2 || slots.calls[0] != slots.calls[1] {
		t.Fatalf("the retry %+v %v; git-slot asked %q", again, err, slots.calls)
	}
	// Another op whose branch git-slot already holds: not its own.
	other, _ := epicBranch("checkout", "op-b")
	slots.slots[other] = filepath.Join(slots.root, "slot-09")
	if wt, _, err := e.openWorktree(ctx, "checkout", "", repo, "op-b"); !hasReason(err, "worktree_branch_exists") {
		t.Fatalf("a branch op-b did not make: %+v %v", wt, err)
	}
	if c, _, _ := e.Store.EpicSlotClaim("op-b"); c.Owned {
		t.Fatalf("op-b's claim owns %+v", c)
	}
}

// The lead's directory is the Epic's dir's counterpart in the slot, and is
// refused when the slot's commit makes it a symlink out of the slot or
// lacks it.
func TestTheLeadsDirStaysInsideItsSlot(t *testing.T) {
	top, slot, outside := physical(t, t.TempDir()), physical(t, t.TempDir()), physical(t, t.TempDir())
	for _, d := range []string{filepath.Join(top, "web"), filepath.Join(top, "api"), filepath.Join(top, "gone"), filepath.Join(slot, "web")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(slot, "api")); err != nil {
		t.Fatal(err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "web")); err != nil || d != filepath.Join(slot, "web") {
		t.Fatalf("web: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, top); err != nil || d != slot {
		t.Fatalf("the top: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "api")); !hasReason(err, "worktree_dir_outside") {
		t.Fatalf("a symlink out of the slot: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "gone")); !hasReason(err, "worktree_dir_missing") {
		t.Fatalf("a dir the slot lacks: %q %v", d, err)
	}
}

func hasReason(err error, reason string) bool {
	_, r := guardReason(err)
	return r == reason
}

// A git-slot that made the op's branch and then failed after it (a
// post-assign hook) leaves the slot the op's: once the hook is fixed, the
// op's retry takes it back; another op's claim on the branch name never.
func TestAnOpKeepsTheSlotAFailedHookLeftIt(t *testing.T) {
	e, _, _, goal, slots := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	ctx := context.Background()
	branch, _ := epicBranch("x", "op-h")
	allocated := filepath.Join(slots.root, "slot-07")
	slots.err = &SlotError{Code: "hook_failed", Message: "post-assign exited 42", Allocated: &Slot{Path: allocated, Branch: branch, CreatedBranch: true}}
	if _, _, err := e.openWorktree(ctx, "x", "", repo, "op-h"); !hasReason(err, "worktree_hook_failed") {
		t.Fatalf("the failed hook: %v", err)
	}
	if c, _, _ := e.Store.EpicSlotClaim("op-h"); !c.Owned || c.Path != allocated {
		t.Fatalf("the claim after the failed hook: %+v", c)
	}
	slots.err = nil
	if err := os.MkdirAll(allocated, 0o700); err != nil {
		t.Fatal(err)
	}
	slots.slots = map[string]string{branch: allocated}
	wt, _, err := e.openWorktree(ctx, "x", "", repo, "op-h")
	if err != nil || wt == nil || wt.Dir != allocated {
		t.Fatalf("the retry once the hook is fixed: %+v %v", wt, err)
	}
}

// The real git-slot's envelope for a post-assign hook that fails names the
// slot it made the branch in, and the same branch from the same commit is
// that slot once the hook passes.
func TestGitSlotNamesTheSlotAFailedHookLeft(t *testing.T) {
	bin, err := exec.LookPath("git-slot")
	if err != nil {
		t.Skip("git-slot is not on PATH")
	}
	repo := filepath.Join(physical(t, t.TempDir()), "app")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	gitCommitted(t, repo)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := t.TempDir()
	t.Setenv("GIT_SLOT_STATE_DIR", state)
	cfg := filepath.Join(state, "config.toml")
	if err := os.WriteFile(cfg, []byte("post-assign = \"exit 42\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(out))
	g := GitSlot{Bin: bin}
	_, err = g.Assign(context.Background(), repo, "epic/x-00aa", base)
	var se *SlotError
	if !errors.As(err, &se) || se.Code != "hook_failed" || se.Allocated == nil || se.Allocated.Branch != "epic/x-00aa" || se.Allocated.Path == "" {
		t.Fatalf("a failed post-assign hook: %#v %v", se, err)
	}
	if err := os.WriteFile(cfg, []byte("post-assign = \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := g.Assign(context.Background(), repo, "epic/x-00aa", base)
	if err != nil || again.Path != se.Allocated.Path || again.CreatedBranch {
		t.Fatalf("the same branch once the hook passes: %+v %v", again, err)
	}
}

// Any git-slot failure whose envelope says it changed something and names
// the branch it made, with its path, gives the slot (submodules_incomplete
// as well as hook_failed); one that changed nothing, or names another
// branch, gives none.
func TestGitSlotKeepsAnAllocationFromAnyChangedFailure(t *testing.T) {
	dir := t.TempDir()
	stub := func(envelope string) GitSlot {
		bin := filepath.Join(dir, "git-slot")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat <<'JSON'\n"+envelope+"\nJSON\nexit 7\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return GitSlot{Bin: bin}
	}
	for _, c := range []struct {
		name, envelope string
		allocated      bool
	}{
		{"submodules_incomplete", `{"ok":false,"v":1,"error":{"code":"submodules_incomplete","message":"m"},"changed":true,"exit":7,"data":{"path":"/s/slot-02","branch":"epic/x-01","created_branch":true}}`, true},
		{"changed nothing", `{"ok":false,"v":1,"error":{"code":"submodules_incomplete","message":"m"},"changed":false,"exit":7,"data":{"path":"/s/slot-02","branch":"epic/x-01","created_branch":true}}`, false},
		{"another branch", `{"ok":false,"v":1,"error":{"code":"hook_failed","message":"m"},"changed":true,"exit":7,"data":{"path":"/s/slot-02","branch":"epic/y-01","created_branch":true}}`, false},
		{"a branch it did not make", `{"ok":false,"v":1,"error":{"code":"hook_failed","message":"m"},"changed":true,"exit":7,"data":{"path":"/s/slot-02","branch":"epic/x-01","created_branch":false}}`, false},
	} {
		_, err := stub(c.envelope).Assign(context.Background(), dir, "epic/x-01", "HEAD")
		var se *SlotError
		if !errors.As(err, &se) || (se.Allocated != nil) != c.allocated || c.allocated && (se.Allocated.Path != "/s/slot-02" || se.Allocated.Branch != "epic/x-01") {
			t.Errorf("%s: %#v %v", c.name, se, err)
		}
	}
}
