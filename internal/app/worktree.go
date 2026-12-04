package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/est7/rex-amq-adapter/internal/fault"
)

// A delivery Epic's lead starts in a worktree of its own: epic open asks
// git-slot for a warm slot on a branch of the Epic's, and the lead's pane,
// its folder trust, and so every agent it starts there work in that slot,
// while the Epic's recorded dir stays the repository's main checkout. A
// design Epic edits nothing and a directory outside git has no worktree to
// take; with git-slot not on PATH the lead starts in the main checkout. Each
// of those is said in the result (no_worktree), never reported as isolation.

// Slot is a worktree git-slot handed to a branch.
type Slot struct {
	Path   string
	Branch string
	// CreatedBranch says the branch did not exist before this assignment.
	CreatedBranch bool
}

// Slots hands branches warm worktrees of a repository.
type Slots interface {
	// Assign gives branch a slot of the repository at repo, a new branch
	// starting at from; the same branch again returns the slot holding it.
	Assign(ctx context.Context, repo, branch, from string) (Slot, error)
}

// gitSlotFor bounds one assignment, network included (git-slot asks origin
// whether it has the branch).
const gitSlotFor = 30 * time.Second

// GitSlot runs the git-slot CLI.
type GitSlot struct{ Bin string }

// SlotError is a git-slot refusal or failure: its error code and message.
type SlotError struct {
	Code, Message, Hint string
}

func (e *SlotError) Error() string {
	s := "git-slot " + e.Code + ": " + e.Message
	if e.Hint != "" {
		s += " (" + e.Hint + ")"
	}
	return s
}

// Assign runs `git-slot assign`, with no hook skipped: a project hook the
// user has not approved stops it (hook_unapproved), which is theirs to
// approve.
func (g GitSlot) Assign(ctx context.Context, repo, branch, from string) (Slot, error) {
	ctx, cancel := context.WithTimeout(ctx, gitSlotFor+5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.Bin, "-C", repo, "--json", "--no-input", "assign", branch, "--from", from, "--no-cd", "--timeout", gitSlotFor.String())
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	runErr := cmd.Run()
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Path          string `json:"path"`
			Branch        string `json:"branch"`
			CreatedBranch bool   `json:"created_branch"`
		} `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		if runErr == nil {
			runErr = err
		}
		return Slot{}, fmt.Errorf("git-slot assign %s: %w: %s", branch, runErr, strings.TrimSpace(errOut.String()))
	}
	if !env.OK {
		return Slot{}, &SlotError{Code: env.Error.Code, Message: env.Error.Message, Hint: env.Error.Hint}
	}
	if env.Data.Path == "" {
		return Slot{}, fmt.Errorf("git-slot assign %s named no path", branch)
	}
	return Slot{Path: env.Data.Path, Branch: env.Data.Branch, CreatedBranch: env.Data.CreatedBranch}, nil
}

// EpicWorktree is the worktree an Epic's lead started in: Dir, the lead's
// directory in the slot (the slot itself, or the same subdirectory of it
// that the Epic's dir is of its repository), on Branch.
type EpicWorktree struct {
	Dir    string `json:"dir"`
	Branch string `json:"branch"`
}

// Why an Epic's lead starts in the main checkout (no_worktree).
const (
	noWorktreeDesign = "design Epic"
	noWorktreeNoGit  = "not a git repository"
	noWorktreeNoSlot = "git-slot is not on PATH"
)

// worktreePlan is what openWorktree would do for an Epic of crewName in
// dir: the repository's top level, or why there is no worktree to take.
func (e Env) worktreePlan(ctx context.Context, crewName, dir string) (top, none string) {
	if crewName == designCrew {
		return "", noWorktreeDesign
	}
	top, ok := gitTopLevel(ctx, dir)
	if !ok {
		return "", noWorktreeNoGit
	}
	if e.Slots == nil {
		return "", noWorktreeNoSlot
	}
	return top, ""
}

// openWorktree takes the worktree an Epic's lead starts in, for an Epic
// named name of crewName in dir (physical). With opID the branch is the
// op's, so a retry gets the slot the first run took; without one it is
// fresh, and a branch that already existed is refused rather than shared.
// none says why there is none; a git-slot failure is returned, and no
// session is started on it.
func (e Env) openWorktree(ctx context.Context, name, crewName, dir, opID string) (wt *EpicWorktree, none string, err error) {
	top, none := e.worktreePlan(ctx, crewName, dir)
	if none != "" {
		return nil, none, nil
	}
	branch, err := epicBranch(name, opID)
	if err != nil {
		return nil, "", err
	}
	slot, err := e.Slots.Assign(ctx, top, branch, "HEAD")
	if err != nil {
		var se *SlotError
		if errors.As(err, &se) {
			return nil, "", refusal(fault.FailedPrecondition, "worktree_"+se.Code, "the Epic's worktree: %v", se)
		}
		return nil, "", fmt.Errorf("the Epic's worktree: %w", err)
	}
	if opID == "" && !slot.CreatedBranch {
		return nil, "", refusal(fault.Conflict, "worktree_branch_exists", "the Epic's worktree branch %s already existed; it is not this Epic's alone", branch)
	}
	rel, err := filepath.Rel(top, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil, "", fmt.Errorf("the Epic's dir %s is not inside its repository %s", dir, top)
	}
	return &EpicWorktree{Dir: filepath.Join(slot.Path, rel), Branch: slot.Branch}, "", nil
}

// gitTopLevel is the physical top level of the git work tree dir is in.
func gitTopLevel(ctx context.Context, dir string) (string, bool) {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", false
	}
	top, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	return top, err == nil && top != ""
}

// epicBranch is the branch of an Epic's worktree: epic/<name>-<8 hex>, the
// hex from opID when there is one, else random.
func epicBranch(name, opID string) (string, error) {
	var tag string
	if opID != "" {
		sum := sha256.Sum256([]byte(opID))
		tag = hex.EncodeToString(sum[:4])
	} else {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		tag = hex.EncodeToString(b)
	}
	return "epic/" + branchSlug(name) + "-" + tag, nil
}

// branchSlug is name as a branch component: lowercase ASCII letters and
// digits, other runs as one '-', at most 40 bytes, "epic" when nothing is
// left.
func branchSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "epic"
	}
	return s
}

// worktreeBrief is what the lead is told of the worktree it starts in.
func worktreeBrief(wt *EpicWorktree, dir string) string {
	if wt == nil {
		return ""
	}
	return " You start in " + wt.Dir + ", a worktree on branch " + wt.Branch + " allocated for this Epic; " + dir +
		" is the repository's main checkout: leave it untouched. Cut your Slice branches here (`git switch -c <branch>`), one after another."
}
