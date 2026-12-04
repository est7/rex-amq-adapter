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
	"github.com/est7/rex-amq-adapter/internal/store"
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
// Allocated is the slot git-slot made the branch in before a later step
// failed (a post-assign hook, hook_failed; a submodule it could not check
// out, submodules_incomplete), when its envelope proves it: changed, and
// data naming the branch, its path, and created_branch.
type SlotError struct {
	Code, Message, Hint string
	Allocated           *Slot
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
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
		Data    struct {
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
		se := &SlotError{Code: env.Error.Code, Message: env.Error.Message, Hint: env.Error.Hint}
		if env.Changed && env.Data.CreatedBranch && env.Data.Branch == branch && env.Data.Path != "" {
			se.Allocated = &Slot{Path: env.Data.Path, Branch: branch, CreatedBranch: true}
		}
		return Slot{}, se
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
// named name of crewName in dir (physical). The lead's directory is the
// same subdirectory of the slot as dir is of its repository, and must
// resolve inside the slot. A branch git-slot did not make for this Epic is
// never taken: without opID the branch is fresh and random; with one, the
// op's claim (store.EpicSlotClaim), written before git-slot is asked, keeps
// its branch and start commit for a retry, and records the slot once
// git-slot says it made the branch, which alone lets a retry take it again.
// none says why there is none; a git-slot failure is returned, and no
// session is started on it. The caller holds opID's op lock.
func (e Env) openWorktree(ctx context.Context, name, crewName, dir, opID string) (wt *EpicWorktree, none string, err error) {
	top, none := e.worktreePlan(ctx, crewName, dir)
	if none != "" {
		return nil, none, nil
	}
	claim, claimed, err := e.slotClaim(ctx, name, dir, opID)
	if err != nil {
		return nil, "", err
	}
	slot, err := e.Slots.Assign(ctx, top, claim.Branch, claim.Base)
	if err != nil {
		var se *SlotError
		if errors.As(err, &se) {
			// git-slot made this op's branch and then failed after it: the
			// slot is this op's, so a retry once the cause is fixed takes it.
			if a := se.Allocated; a != nil && claimed && a.Branch == claim.Branch {
				claim.Owned, claim.Path = true, a.Path
				if err := e.Store.PutEpicSlotClaim(claim); err != nil {
					return nil, "", fmt.Errorf("record the Epic's worktree %s: %w", a.Path, err)
				}
			}
			return nil, "", refusal(fault.FailedPrecondition, "worktree_"+se.Code, "the Epic's worktree: %v", se)
		}
		return nil, "", fmt.Errorf("the Epic's worktree: %w", err)
	}
	switch {
	case slot.CreatedBranch && claimed:
		claim.Owned, claim.Path = true, slot.Path
		if err := e.Store.PutEpicSlotClaim(claim); err != nil {
			return nil, "", fmt.Errorf("record the Epic's worktree %s: %w", slot.Path, err)
		}
	case slot.CreatedBranch:
	case !claim.Owned || claim.Path != slot.Path:
		return nil, "", refusal(fault.Conflict, "worktree_branch_exists", "the Epic's worktree branch %s already existed and nothing records this Epic making it; it is not this Epic's alone (git-slot holds it in %s)", claim.Branch, slot.Path)
	}
	lead, err := withinSlot(slot.Path, top, dir)
	if err != nil {
		return nil, "", err
	}
	return &EpicWorktree{Dir: lead, Branch: slot.Branch}, "", nil
}

// slotClaim is the branch and start commit to ask git-slot for: opID's
// claim when a run under it already asked (claimed), else a new one, cut
// from dir's HEAD, recorded before git-slot is asked when there is an opID.
func (e Env) slotClaim(ctx context.Context, name, dir, opID string) (c store.EpicSlotClaim, claimed bool, err error) {
	if opID != "" {
		if c, ok, err := e.Store.EpicSlotClaim(opID); err != nil || ok {
			return c, err == nil, err
		}
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD^{commit}").Output()
	if err != nil {
		return c, false, refusal(fault.FailedPrecondition, "worktree_no_head", "the Epic's worktree: %s has no commit to start from: %v", dir, err)
	}
	branch, err := epicBranch(name, opID)
	if err != nil {
		return c, false, err
	}
	c = store.EpicSlotClaim{OpID: opID, Branch: branch, Base: strings.TrimSpace(string(out))}
	if opID == "" {
		return c, false, nil
	}
	if err := e.Store.PutEpicSlotClaim(c); err != nil {
		return c, false, fmt.Errorf("record the Epic's worktree claim: %w", err)
	}
	return c, true, nil
}

// withinSlot is the lead's directory in slot: the same subdirectory of it
// as dir is of top, resolved, and refused when it is missing or resolves
// outside the slot (a symlink the slot's commit tracks).
func withinSlot(slot, top, dir string) (string, error) {
	rel, err := filepath.Rel(top, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("the Epic's dir %s is not inside its repository %s", dir, top)
	}
	root, err := filepath.EvalSymlinks(slot)
	if err != nil {
		return "", fmt.Errorf("the Epic's worktree %s: %w", slot, err)
	}
	lead, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if err != nil {
		return "", refusal(fault.FailedPrecondition, "worktree_dir_missing", "the Epic's dir %s has no counterpart in its worktree %s: %v", rel, root, err)
	}
	if lead != root && !strings.HasPrefix(lead, root+string(filepath.Separator)) {
		return "", refusal(fault.FailedPrecondition, "worktree_dir_outside", "the Epic's dir %s resolves to %s in its worktree, outside %s", rel, lead, root)
	}
	return lead, nil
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

// epicBranch is the branch of an Epic's worktree: epic/<name>-<16 hex>,
// the hex from opID when there is one, else random. The name is not proof
// of ownership (openWorktree's claim is); it keeps two ops apart.
func epicBranch(name, opID string) (string, error) {
	var tag string
	if opID != "" {
		sum := sha256.Sum256([]byte(opID))
		tag = hex.EncodeToString(sum[:8])
	} else {
		b := make([]byte, 8)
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

// worktreeBrief is what the lead is told of the directory it starts in:
// the worktree allocated for it, or, with none, dir and why (none). Only a
// git checkout left without a slot has branches to keep clear of; a design
// Epic edits nothing and is told nothing.
func worktreeBrief(wt *EpicWorktree, dir, none string) string {
	if wt == nil {
		switch none {
		case "", noWorktreeDesign:
			return ""
		case noWorktreeNoSlot:
			return " You start in " + dir + ", the repository's checkout itself: no worktree was allocated for this Epic (" + none + "). " +
				"Leave its branch and changes alone; cut your Slice branches in a worktree of your own (skill run-goal)."
		default:
			return " You start in " + dir + ": no worktree was allocated for this Epic (" + none + ")."
		}
	}
	return " You start in " + wt.Dir + ", a worktree on branch " + wt.Branch + " allocated for this Epic; " + dir +
		" is the repository's main checkout: leave it untouched. Cut your Slice branches here (`git switch -c <branch>`), one after another."
}
