package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/rex"
)

func spawnDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func agyAncestors(pid int) func() ([]proc, error) {
	return func() ([]proc, error) {
		return []proc{
			{PID: os.Getpid(), Name: "rex-amq-adapter"},
			{PID: pid, Name: "agy"},
			{PID: 1, Name: "launchd"},
		}, nil
	}
}

// Reproduces the live four-part incident's admission poisoning: a dead
// standalone lease (role: "") left on disk in an otherwise empty shell session
// must be probed and reaped before admission so a resuming personal agent can
// take over its handle and establish the Hub session.
func TestGhostLeaseReapedBeforeAdmissionLetsPersonalTakeOver(t *testing.T) {
	t.Run("dead standalone ghost in closed block does not poison personal takeover", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-2 * time.Hour)},
		)

		zero := 0
		r, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:new"}, HookInput{ConversationID: "conv-61", InvocationNum: &zero})
		if err != nil {
			t.Fatalf("PreInvocation failed: %v", err)
		}
		if strings.Contains(r.Notice, "no AMQ identity") || strings.Contains(r.Notice, "Epic") {
			t.Fatalf("personal agent was refused despite only a dead ghost lease: notice=%q", r.Notice)
		}
		ghost := recordNamed(t, e, "agy-79")
		if ghost.Live() {
			t.Fatalf("dead ghost lease agy-79 is still live: %+v", ghost)
		}
		if p := ghost.departure(); p == nil || p.DepartReason != "agent_gone" || p.Unfinished {
			t.Fatalf("dead ghost agy-79 departure not settled cleanly: %+v", p)
		}
		got := recordNamed(t, e, "agy-61")
		if !got.Live() || got.BlockID != "block:new" || got.SessionID != "session:solar" || got.Role != core.PersonalRole {
			t.Fatalf("agy-61 did not take over into session:solar: %+v", got)
		}
		if got.lease.Epoch != 2 {
			t.Fatalf("agy-61 takeover epoch = %d, want 2", got.lease.Epoch)
		}
		if p, ok, err := e.Store.SessionPolicy("session:solar"); err != nil || !ok || !p.Hub() {
			t.Fatalf("session:solar policy = %+v ok=%v err=%v, want Hub", p, ok, err)
		}
		if !strings.Contains(diag.String(), "takes over agy-61") {
			t.Errorf("committed takeover missing from diagnostics:\n%s", diag.String())
		}
	})

	t.Run("dead ghost in same block reaped before AutoPersonal", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:same"] = "window:same"
		term.sessions["window:same"] = "session:solar"
		term.fgs["block:same"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:same", SessionID: "session:solar", WindowID: "window:same", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

		a, err := e.Adopt(context.Background(), Location{Block: "block:same"}, core.Agy, HookInput{SessionID: "conv-new"})
		if err != nil {
			t.Fatalf("Adopt failed: %v", err)
		}
		if a.Agent.Role != core.PersonalRole {
			t.Fatalf("new agent role = %q, want %q", a.Agent.Role, core.PersonalRole)
		}
		ghost := recordNamed(t, e, "agy-79")
		if ghost.Live() || ghost.departReason() != "agent_gone" {
			t.Fatalf("ghost in same block = live:%v reason:%q", ghost.Live(), ghost.departReason())
		}
	})

	t.Run("closed block ghost with unknown PID reaped via block_gone", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:closed-ghost")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "codex-79", Kind: core.Codex, Role: "", BlockID: "block:closed-ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: 0, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

		a, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-new"})
		if err != nil {
			t.Fatalf("Adopt failed: %v", err)
		}
		if a.Agent.Role != core.PersonalRole {
			t.Fatalf("new agent role = %q, want %q", a.Agent.Role, core.PersonalRole)
		}
		ghost := recordNamed(t, e, "codex-79")
		if ghost.Live() || ghost.departReason() != core.CodeBlockGone {
			t.Fatalf("closed-block ghost = live:%v reason:%q, want departed %s", ghost.Live(), ghost.departReason(), core.CodeBlockGone)
		}
	})
}

// A ghost lease probed as dead that is resumed by a live process before Commit
// acquires LockLifecycle must trigger errStaleProbe rather than being evicted.
func TestGhostLeaseStaleProbeDoesNotEvictResumedAgent(t *testing.T) {
	e, term, hubDir := hubWorld(t)
	deadGhost := spawnDeadPID(t)
	liveResumed := sbAgent(t)
	liveAgy := sbAgent(t)

	term.mu.Lock()
	term.windows["block:new"] = "window:new"
	term.sessions["window:new"] = "session:solar"
	term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
	term.mu.Unlock()
	e.Ancestors = agyAncestors(liveAgy.Process.Pid)

	put(t, e, seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

	in := HookInput{SessionID: "conv-new"}
	p, err := e.probeAdoption(context.Background(), Location{Block: "block:new"}, core.Agy, in)
	if err != nil {
		t.Fatal(err)
	}
	// Before Commit acquires LockLifecycle, agy-79 resumes with a live PID.
	old := recordNamed(t, e, "agy-79")
	resumedLease := *old.lease
	resumedLease.Incarnation = incarnation(fakeServer, liveResumed.Process.Pid)
	resumedLease.BlockID = "block:resumed"
	if _, err := e.Store.AcquireLease(resumedLease, e.Now()); err != nil {
		t.Fatal(err)
	}

	if _, err := e.commitAdoption(context.Background(), p, core.Agy, in); !errors.Is(err, errStaleProbe) {
		t.Fatalf("commitAdoption with resumed ghost = %v, want errStaleProbe", err)
	}
	now := recordNamed(t, e, "agy-79")
	if !now.Live() || now.BlockID != "block:resumed" || now.pid() != liveResumed.Process.Pid {
		t.Fatalf("stale probe evicted resumed agent agy-79: %+v", now)
	}
}

// Live crew agents (even when temporarily behind another foreground process,
// such as an editor) and recorded Epic policies still refuse personal agents,
// and Commit must never emit a premature "takes over" log when admission fails.
func TestLiveEpicAndLiveCrewStillRefusePersonalWithoutPrematureTakeoverLog(t *testing.T) {
	t.Run("live crew agent temporarily not foreground still blocks personal", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		liveCrew := sbAgent(t)
		editor := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:epic"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:old-personal")
		// Crew agent is alive, but another process holds its pane foreground.
		term.fgs["block:crew"] = rex.Process{PID: editor.Process.Pid, Name: "vim"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "codex-09", Kind: core.Codex, Role: "implementer", BlockID: "block:crew", SessionID: "session:epic", WindowID: "window:crew", AgentPID: liveCrew.Process.Pid, AgentSessionID: "conv-crew", AdoptedAt: e.Now().Add(-time.Minute)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		var hr *HubRefusal
		if !errors.As(err, &hr) || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if crew := recordNamed(t, e, "codex-09"); !crew.Live() {
			t.Fatalf("live crew agent codex-09 was wrongly reaped: %+v", crew)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on refused adoption:\n%s", diag.String())
		}
	})

	t.Run("recorded PolicyEpic still refuses personal with no lease mutation or takeover log", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:epic", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		var hr *HubRefusal
		if !errors.As(err, &hr) || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on PolicyEpic refusal:\n%s", diag.String())
		}
	})

	t.Run("dead ghost beside live crew still refuses personal without mutating leases", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		liveCrew := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:mixed"
		term.sessions["window:new"] = "session:mixed"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:crew"] = rex.Process{PID: liveCrew.Process.Pid, Name: "codex"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:mixed", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "codex-09", Kind: core.Codex, Role: "implementer", BlockID: "block:crew", SessionID: "session:mixed", WindowID: "window:crew", AgentPID: liveCrew.Process.Pid, AgentSessionID: "conv-crew", AdoptedAt: e.Now().Add(-time.Minute)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		var hr *HubRefusal
		if !errors.As(err, &hr) || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if crew := recordNamed(t, e, "codex-09"); !crew.Live() {
			t.Fatalf("live crew agent codex-09 was wrongly reaped: %+v", crew)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on refused adoption:\n%s", diag.String())
		}
	})
}

// Antigravity has no UserPromptSubmit hook; PreInvocation turn starts
// (invocationNum == 0 or omitted) must surface HubRefusal and
// DuplicateSessionError visibly while mid-turn model calls (invocationNum > 0)
// and Stop remain silent, and ErrHubRefused must always be logged to Diagnostics.
func TestAgyPreInvocationSurfacesRefusalsAndLogsDiagnostics(t *testing.T) {
	zero, one := 0, 1

	t.Run("ErrHubRefused surfaced on SessionStart and PreInvocation turn starts and logged", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})

		for _, c := range []struct {
			name       string
			event      string
			in         HookInput
			wantNotice bool
		}{
			{"SessionStart", EventSessionStart, HookInput{ConversationID: "conv-61"}, true},
			{"PreInvocation invocationNum=0", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &zero}, true},
			{"PreInvocation invocationNum omitted", EventPreInvocation, HookInput{ConversationID: "conv-61"}, true},
			{"PreInvocation invocationNum=1", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &one}, false},
			{"Stop", EventStop, HookInput{ConversationID: "conv-61"}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				diag := captureDiagnostics(t)
				r, err := e.Hook(context.Background(), c.event, core.Agy, Location{Block: "block:new"}, c.in)
				if err != nil {
					t.Fatalf("Hook %s failed: %v", c.event, err)
				}
				if c.wantNotice {
					if !strings.Contains(r.Notice, "personal agent lives only in a Hub session") {
						t.Errorf("notice = %q, want HubRefusal notice", r.Notice)
					}
					rendered, err := Render(core.Agy, c.event, r)
					if err != nil || !strings.Contains(rendered, "injectSteps") {
						t.Errorf("Render(%s) = %q, err=%v; want injectSteps", c.event, rendered, err)
					}
				} else if r.Notice != "" {
					t.Errorf("notice = %q, want empty", r.Notice)
				}
				if !strings.Contains(diag.String(), core.ReasonNoPersonal) {
					t.Errorf("ErrHubRefused not logged to Diagnostics:\n%s", diag.String())
				}
				if strings.Contains(diag.String(), "takes over") {
					t.Errorf("premature takeover logged to Diagnostics:\n%s", diag.String())
				}
			})
		}
	})

	t.Run("DuplicateSessionError surfaced on agy PreInvocation turn starts", func(t *testing.T) {
		e, term, _ := hubWorld(t)
		incAgy := sbAgent(t)
		dupAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:inc"] = "window:inc"
		term.windows["block:dup"] = "window:dup"
		term.sessions["window:inc"] = "session:plain"
		term.sessions["window:dup"] = "session:plain"
		term.fgs["block:inc"] = rex.Process{PID: incAgy.Process.Pid, Name: "agy"}
		term.fgs["block:dup"] = rex.Process{PID: dupAgy.Process.Pid, Name: "agy"}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(dupAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-10", Kind: core.Agy, BlockID: "block:inc", SessionID: "session:plain", WindowID: "window:inc", AgentPID: incAgy.Process.Pid, AgentSessionID: "conv-dup", AdoptedAt: e.Now().Add(-time.Minute)})

		want := "conversation conv-dup is live as agy-10 in block:inc; this pane has no AMQ identity until that pane closes"
		for _, c := range []struct {
			name       string
			event      string
			in         HookInput
			wantNotice string
		}{
			{"PreInvocation invocationNum=0", EventPreInvocation, HookInput{ConversationID: "conv-dup", InvocationNum: &zero}, want},
			{"PreInvocation invocationNum omitted", EventPreInvocation, HookInput{ConversationID: "conv-dup"}, want},
			{"PreInvocation invocationNum=1", EventPreInvocation, HookInput{ConversationID: "conv-dup", InvocationNum: &one}, ""},
			{"Stop", EventStop, HookInput{ConversationID: "conv-dup"}, ""},
		} {
			t.Run(c.name, func(t *testing.T) {
				diag := captureDiagnostics(t)
				r, err := e.Hook(context.Background(), c.event, core.Agy, Location{Block: "block:dup"}, c.in)
				if err != nil {
					t.Fatalf("Hook %s failed: %v", c.event, err)
				}
				if r.Notice != c.wantNotice {
					t.Errorf("notice = %q, want %q", r.Notice, c.wantNotice)
				}
				if !strings.Contains(diag.String(), want) {
					t.Errorf("DuplicateSessionError not logged to Diagnostics:\n%s", diag.String())
				}
			})
		}
	})
}
