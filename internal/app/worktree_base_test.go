package app

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitOut is git's trimmed output in dir.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// behindOrigin leaves repo's main checkout behind its origin: origin (a
// bare repository, made when repo has none) gets a commit repo has never
// fetched, so repo's main and its origin/main stay where they were. It
// returns origin's new tip.
func behindOrigin(t *testing.T, repo string) string {
	t.Helper()
	if exec.Command("git", "-C", repo, "remote", "get-url", "origin").Run() != nil {
		bare := filepath.Join(physical(t, t.TempDir()), "origin.git")
		gitIn(t, filepath.Dir(bare), "init", "-q", "--bare", "-b", "main", bare)
		gitIn(t, repo, "remote", "add", "origin", bare)
		gitIn(t, repo, "push", "-q", "-u", "origin", "main")
	}
	url := gitOut(t, repo, "remote", "get-url", "origin")
	// origin's default branch is main, whatever init.defaultBranch says.
	gitIn(t, url, "symbolic-ref", "HEAD", "refs/heads/main")
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(other), "clone", "-q", "-b", "main", url, other)
	gitIn(t, other, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "ahead")
	gitIn(t, other, "push", "-q", "origin", "HEAD:main")
	return gitOut(t, other, "rev-parse", "HEAD")
}

// A delivery Epic's branch starts at origin's default branch as it is now,
// not at a main checkout left behind it: epic open asks origin, fetches
// that branch into its remote-tracking ref, and asks git-slot for the
// branch from its tip. The main checkout's branch, HEAD, and files stay as
// they were.
func TestTheLeadsBranchStartsAtOriginsFreshDefaultBranch(t *testing.T) {
	e, _, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	stale := gitOut(t, repo, "rev-parse", "HEAD")
	tip := behindOrigin(t, repo)
	if tip == stale || gitOut(t, repo, "rev-parse", "origin/main") != stale {
		t.Fatalf("the world: origin's tip %s, the checkout %s", tip, stale)
	}
	status := gitOut(t, repo, "status", "--porcelain")
	res, err := openWithin(e, loc, EpicRequest{Name: "fresh", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if res.SessionID == "" || res.Worktree == nil {
		t.Fatalf("open: %+v %v", res, err)
	}
	got := stub.verbs("assign")
	if want := "assign " + res.Worktree.Branch + " --new-branch --from " + tip + " "; len(got) != 1 || !strings.HasPrefix(got[0], want) {
		t.Fatalf("git-slot was asked %q, want prefix %q (the checkout's stale HEAD is %s)", got, want, stale)
	}
	if head, branch, now := gitOut(t, repo, "rev-parse", "HEAD"), gitOut(t, repo, "symbolic-ref", "HEAD"), gitOut(t, repo, "status", "--porcelain"); head != stale || branch != "refs/heads/main" || now != status {
		t.Fatalf("the main checkout moved: %s at %s (was main at %s), status %q (was %q)", branch, head, stale, now, status)
	}
	if fetched := gitOut(t, repo, "rev-parse", "origin/main"); fetched != tip {
		t.Errorf("origin/main is %s after the open, want the fetched %s", fetched, tip)
	}
}

// What the lead's branch started at is in the result: origin's default
// branch as fetched, or the main checkout's HEAD with why: no origin (as
// before), an origin that refuses, and one that never answers, which costs
// the open its bounded share and nothing more. A dry run reports the base
// the open would use.
func TestTheResultSaysWhichBaseTheLeadsBranchStartedAt(t *testing.T) {
	for _, c := range []struct {
		name   string
		origin func(t *testing.T, repo string) string // the URL, "" for none
		from   string
		why    string // Fallback's prefix
	}{
		{"fetched", nil, "origin/main", ""},
		{"no origin", func(*testing.T, string) string { return "" }, "HEAD", baseNoOrigin},
		{"refused", func(t *testing.T, _ string) string { return filepath.Join(t.TempDir(), "missing.git") }, "HEAD", "asking origin for its default branch failed: "},
		{"silent", func(t *testing.T, repo string) string {
			gitIn(t, repo, "config", "protocol.ext.allow", "always")
			return "ext::sleep 5"
		}, "HEAD", "origin did not answer within "},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _, loc, goal, stub := worktreeWorld(t)
			repo := physical(t, filepath.Dir(goal))
			want := gitOut(t, repo, "rev-parse", "HEAD")
			if c.origin == nil {
				want = behindOrigin(t, repo)
			} else if url := c.origin(t, repo); url != "" {
				gitIn(t, repo, "remote", "add", "origin", url)
			}
			req := EpicRequest{Name: "base", Dir: repo, Goal: goal, Asked: "go"}
			if c.name == "fetched" {
				dry := req
				dry.DryRun = true
				plan, err := openWithin(e, loc, dry, slotOpenBudget)
				if err != nil || plan.Plan == nil || plan.Plan.WorktreeBase == nil || *plan.Plan.WorktreeBase != (WorktreeBase{Commit: want, From: c.from}) {
					t.Fatalf("the dry run's plan %+v %v", plan.Plan, err)
				}
			}
			res, err := openWithin(e, loc, req, slotOpenBudget)
			if res.SessionID == "" || res.Worktree == nil || res.WorktreeBase == nil {
				t.Fatalf("open: %+v %v", res, err)
			}
			b := *res.WorktreeBase
			if b.Commit != want || b.From != c.from || !strings.HasPrefix(b.Fallback, c.why) || (c.why == "") != (b.Fallback == "") {
				t.Fatalf("worktree_base %+v, want commit %s from %s, fallback %q…", b, want, c.from, c.why)
			}
			if got := stub.verbs("assign"); len(got) != 1 || !strings.Contains(got[0], " --from "+want+" ") {
				t.Fatalf("git-slot was asked %q, want --from %s", got, want)
			}
		})
	}
}

// The real git-slot puts the lead's slot at origin's fresh tip while the
// main checkout sits behind it.
func TestTheRealGitSlotStartsTheLeadAtOriginsFreshTip(t *testing.T) {
	e, _, loc, goal, _ := realWorld(t, true)
	repo := physical(t, filepath.Dir(goal))
	stale := gitOut(t, repo, "rev-parse", "HEAD")
	tip := behindOrigin(t, repo)
	res, err := openWithin(e, loc, EpicRequest{Name: "real fresh", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if res.SessionID == "" || res.Worktree == nil {
		t.Fatalf("open: %+v %v", res, err)
	}
	if head := gitOut(t, res.Worktree.Dir, "rev-parse", "HEAD"); head != tip {
		t.Fatalf("the lead's slot starts at %s, want origin's tip %s (the checkout's HEAD is %s)", head, tip, stale)
	}
	if head := gitOut(t, repo, "rev-parse", "HEAD"); head != stale {
		t.Fatalf("the main checkout moved to %s from %s", head, stale)
	}
}
