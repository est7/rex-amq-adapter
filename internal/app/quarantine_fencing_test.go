package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/amq"
	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/crew"
)

func assertNoQuarantineReason(t *testing.T, e Env, h core.Handle, id string) {
	t.Helper()
	if q, err := e.Store.QuarantineReason(h, id); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quarantine reason for %s/%s: got (%+v, %v), want fs.ErrNotExist", h, id, q, err)
	}
}

// An in-place role transition committed by repeated Adopt (launcher label) keeps
// the same lease epoch, block, session, and fence (placedAsRead == true).
// quarantineFenced must recompute the reader's live endpoint under LockLifecycle
// so an OpControl allowed for the new orchestrator role is kept and its prepared
// reason file is dropped.
func TestQuarantineFencedRejudgesLiveReaderAfterAdoptRoleTransition(t *testing.T) {
	term := &fakeTerm{
		state:    "idle",
		windows:  map[string]string{"block:a": "window:1", "block:n": "window:2"},
		sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic"},
	}
	e := realAmqEnv(t, term)
	ctx := context.Background()

	claudePane(term, "block:a", os.Getpid())
	a1, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-1", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatalf("initial adopt: %v", err)
	}
	h := a1.Agent.Handle
	put(t, e,
		seed{Handle: "agy-01", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", WindowID: "window:2", SessionID: "session:epic", AgentPID: os.Getpid()},
	)
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "agy-01"); err != nil {
		t.Fatal(err)
	}

	staleRec := recordOf(t, e, h)
	if staleRec.Role != "" {
		t.Fatalf("setup: expected empty initial role, got %q", staleRec.Role)
	}

	term.label = "orchestrator | goal"
	if _, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-1", AgentPID: os.Getpid()}); err != nil {
		t.Fatalf("role-taking adopt: %v", err)
	}
	fresh := recordOf(t, e, h)
	if fresh.Role != core.OrchestratorRole || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q placedAsRead=%v, want orchestrator with same placement", fresh.Role, placedAsRead(fresh, staleRec))
	}

	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpControl, ControlRequestID: "req-adopt-1"},
		From:  "agy-01",
		To:    []core.Handle{h},
		Check: true,
		Args:  []string{"--kind", "todo", "--priority", "normal", "--subject", "control", "--body", "go"},
	})
	if err != nil {
		t.Fatalf("narrator control send: %v", err)
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, h); len(q) != 0 {
		t.Fatalf("allowed OpControl %s was quarantined: %v", sent.ID, q)
	}
	unread, err := amq.Unread(e.Paths.Root(), string(h))
	if err != nil || !slices.Equal(unread, []string{sent.ID}) {
		t.Fatalf("unread=%v err=%v, want [%s]", unread, err, sent.ID)
	}
	assertNoQuarantineReason(t, e, h, sent.ID)
}

// An in-place role transition committed by Join (takeRole under LockLifecycle)
// preserves lease placement and fence. quarantineFenced must re-judge against
// the live orchestrator endpoint rather than the caller's pre-lock snapshot.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinRoleTransition(t *testing.T) {
	term := &fakeTerm{
		state:    "idle",
		windows:  map[string]string{"block:a": "window:1", "block:n": "window:2"},
		sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic"},
	}
	e := realAmqEnv(t, term)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()

	put(t, e,
		seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()},
		seed{Handle: "agy-01", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", WindowID: "window:2", SessionID: "session:epic", AgentPID: os.Getpid()},
	)
	for _, h := range []string{"codex-01", "agy-01"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	staleRec := recordOf(t, e, "codex-01")
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.OrchestratorRole); err != nil {
		t.Fatalf("join orchestrator: %v", err)
	}
	fresh := recordOf(t, e, "codex-01")
	if fresh.Role != core.OrchestratorRole || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q placedAsRead=%v, want orchestrator with same placement", fresh.Role, placedAsRead(fresh, staleRec))
	}

	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpControl, ControlRequestID: "req-join-1"},
		From:  "agy-01",
		To:    []core.Handle{"codex-01"},
		Check: true,
		Args:  []string{"--kind", "todo", "--priority", "normal", "--subject", "control", "--body", "go"},
	})
	if err != nil {
		t.Fatalf("narrator control send: %v", err)
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("allowed OpControl %s was quarantined: %v", sent.ID, q)
	}
	unread, err := amq.Unread(e.Paths.Root(), "codex-01")
	if err != nil || !slices.Equal(unread, []string{sent.ID}) {
		t.Fatalf("unread=%v err=%v, want [%s]", unread, err, sent.ID)
	}
	assertNoQuarantineReason(t, e, "codex-01", sent.ID)
}

// Taking the personal role via Join records Hub policy in-place (changing both
// Role and Endpoint.Hub while placedAsRead remains true). Verified mail from a
// same-Hub personal peer in another Rex session must not be quarantined.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinPersonalHubTransition(t *testing.T) {
	e, _, hubDir := hubWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hubDir)
	putHub(t, e, "session:t", hubKey)

	put(t, e,
		seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()},
		seed{Handle: "claude-02", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:c", WindowID: "window:3", SessionID: "session:t", Cwd: hubDir, AgentPID: os.Getpid()},
	)
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	staleRec := recordOf(t, e, "codex-01")
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
		t.Fatalf("join personal: %v", err)
	}
	fresh := recordOf(t, e, "codex-01")
	liveEP, err := e.gatewayEndpoint(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Role != core.PersonalRole || liveEP.Hub != hubKey || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q hub=%q placedAsRead=%v", fresh.Role, liveEP.Hub, placedAsRead(fresh, staleRec))
	}

	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpSend},
		From:  "claude-02",
		To:    []core.Handle{"codex-01"},
		Check: true,
		Args:  []string{"--kind", "todo", "--subject", "hub handoff", "--body", "same hub"},
	})
	if err != nil {
		t.Fatalf("personal peer send: %v", err)
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("allowed same-Hub peer mail %s was quarantined: %v", sent.ID, q)
	}
	assertNoQuarantineReason(t, e, "codex-01", sent.ID)
}

// Joining the pair crew makes an existing implementer the Epic's Lead without
// changing its Identity.Role or placement. quarantineFenced must recompute
// Endpoint.Lead under LockLifecycle rather than checking Role alone.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinPairLeadTransition(t *testing.T) {
	term := &fakeTerm{
		state:    "idle",
		windows:  map[string]string{"block:a": "window:1", "block:n": "window:2"},
		sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic"},
	}
	e := realAmqEnv(t, term)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()

	put(t, e,
		seed{Handle: "codex-01", Kind: core.Codex, Role: implementerRole, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()},
		seed{Handle: "agy-01", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", WindowID: "window:2", SessionID: "session:epic", AgentPID: os.Getpid()},
	)
	for _, h := range []string{"codex-01", "agy-01"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	staleRec := recordOf(t, e, "codex-01")
	staleEP, err := e.gatewayEndpoint(staleRec)
	if err != nil || staleEP.Lead {
		t.Fatalf("setup: expected non-lead before join, got (%+v, %v)", staleEP, err)
	}

	// Simulate the pre-lock denial captured while staleRec was not yet Lead,
	// then Join pair crew (making codex-01 Lead with identical Role & placement).
	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpControl, ControlRequestID: "req-pair-1"},
		From:  "agy-01",
		To:    []core.Handle{"codex-01"},
		Check: false,
		Args:  []string{"--kind", "todo", "--priority", "normal", "--subject", "control", "--body", "go"},
	})
	if err != nil {
		t.Fatalf("seed narrator control: %v", err)
	}
	var joined atomic.Bool
	origNow := e.Now
	e.Now = func() time.Time {
		if joined.CompareAndSwap(false, true) {
			done := make(chan error, 1)
			go func() {
				_, jerr := e.Join(ctx, Location{Block: "block:a"}, pairCrew, "")
				done <- jerr
			}()
			if jerr := <-done; jerr != nil {
				t.Errorf("concurrent join pair: %v", jerr)
			}
		}
		return origNow()
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !joined.Load() {
		t.Fatal("setup: expected quarantineFenced hook to trigger Join")
	}
	fresh := recordOf(t, e, "codex-01")
	liveEP, err := e.gatewayEndpoint(fresh)
	if err != nil || !liveEP.Lead || fresh.Role != staleRec.Role || !placedAsRead(fresh, staleRec) {
		t.Fatalf("post-join: role=%q liveEP=%+v placedAsRead=%v err=%v", fresh.Role, liveEP, placedAsRead(fresh, staleRec), err)
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("allowed pair-lead OpControl %s was quarantined: %v", sent.ID, q)
	}
	assertNoQuarantineReason(t, e, "codex-01", sent.ID)
}

// When a message remains denied after an in-place role transition (readable or
// unreadable header), quarantineFenced must rewrite the quarantine reason with
// the live reader endpoint and live denial decision rather than leaving stale
// pre-lock q.To or reason metadata on disk.
func TestQuarantineFencedUpdatesReasonForStillDeniedMessageAfterRoleChange(t *testing.T) {
	t.Run("readable_updates_decision_and_to", func(t *testing.T) {
		term := &fakeTerm{
			state:    "idle",
			windows:  map[string]string{"block:a": "window:1", "block:n": "window:2"},
			sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic"},
		}
		e := realAmqEnv(t, term)
		e.Crews = func(string) crew.Library { return crew.Load("") }
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		ctx := context.Background()

		put(t, e,
			seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()},
			seed{Handle: "agy-01", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", WindowID: "window:2", SessionID: "session:epic", AgentPID: os.Getpid()},
		)
		for _, h := range []string{"codex-01", "agy-01"} {
			if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
				t.Fatal(err)
			}
		}

		staleRec := recordOf(t, e, "codex-01")
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.OrchestratorRole); err != nil {
			t.Fatalf("join orchestrator: %v", err)
		}

		// Routine (non-control) narrator mail is denied for role="" as
		// ReasonNarratorWorker and still denied for orchestrator as
		// ReasonNarratorRoutine.
		sent, _, err := e.post(ctx, Outgoing{
			Op:    core.Operation{Kind: core.OpSend},
			From:  "agy-01",
			To:    []core.Handle{"codex-01"},
			Check: false,
			Args:  []string{"--kind", "status", "--subject", "routine", "--body", "still denied"},
		})
		if err != nil {
			t.Fatalf("seed narrator routine send: %v", err)
		}

		kept, err := e.admit(ctx, staleRec)
		if err != nil {
			t.Fatalf("admit(staleRec): %v", err)
		}
		if len(kept) != 0 {
			t.Fatalf("kept=%v, want empty", kept)
		}
		q, err := e.Store.QuarantineReason("codex-01", sent.ID)
		if err != nil {
			t.Fatalf("QuarantineReason: %v", err)
		}
		if q.Decision.Allow || q.Decision.Reason != core.ReasonNarratorRoutine {
			t.Fatalf("reason=%+v, want denied %s", q.Decision, core.ReasonNarratorRoutine)
		}
		if q.To.Role != core.OrchestratorRole || !q.To.Lead {
			t.Fatalf("q.To=%+v, want Role=%q Lead=true", q.To, core.OrchestratorRole)
		}
	})

	t.Run("unreadable_header_updates_to", func(t *testing.T) {
		term := &fakeTerm{
			state:    "idle",
			windows:  map[string]string{"block:a": "window:1"},
			sessions: map[string]string{"window:1": "session:epic"},
		}
		e := realAmqEnv(t, term)
		e.Crews = func(string) crew.Library { return crew.Load("") }
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		ctx := context.Background()

		put(t, e, seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()})
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-01"); err != nil {
			t.Fatal(err)
		}
		staleRec := recordOf(t, e, "codex-01")
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.OrchestratorRole); err != nil {
			t.Fatalf("join orchestrator: %v", err)
		}
		if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "codex-01"), "0000-bad.md"), []byte("corrupt header"), 0o600); err != nil {
			t.Fatal(err)
		}

		kept, err := e.admit(ctx, staleRec)
		if err != nil {
			t.Fatalf("admit(staleRec): %v", err)
		}
		if len(kept) != 0 {
			t.Fatalf("kept=%v, want empty", kept)
		}
		q, err := e.Store.QuarantineReason("codex-01", "0000-bad")
		if err != nil {
			t.Fatalf("QuarantineReason: %v", err)
		}
		if q.Decision.Reason != core.ReasonUnreadableHeader {
			t.Fatalf("reason=%+v, want %s", q.Decision, core.ReasonUnreadableHeader)
		}
		if q.To.Role != core.OrchestratorRole || !q.To.Lead {
			t.Fatalf("q.To=%+v, want Role=%q Lead=true", q.To, core.OrchestratorRole)
		}
	})
}

// Concurrent Adopt role transition firing between quarantineFenced's pre-lock
// gatewayEndpoint snapshot and LockLifecycle acquisition must not wrongfully
// quarantine an allowed OpControl message under the race detector.
func TestQuarantineFencedConcurrentAdoptRoleTransitionUnderRace(t *testing.T) {
	term := &fakeTerm{
		state:    "idle",
		windows:  map[string]string{"block:a": "window:1", "block:n": "window:2"},
		sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic"},
	}
	e := realAmqEnv(t, term)
	ctx := context.Background()

	claudePane(term, "block:a", os.Getpid())
	a1, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-race", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatalf("initial adopt: %v", err)
	}
	h := a1.Agent.Handle
	put(t, e,
		seed{Handle: "agy-01", Kind: core.Agy, Role: core.NarratorRole, BlockID: "block:n", WindowID: "window:2", SessionID: "session:epic", AgentPID: os.Getpid()},
	)
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "agy-01"); err != nil {
		t.Fatal(err)
	}

	rec := recordOf(t, e, h)
	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpControl, ControlRequestID: "req-race-1"},
		From:  "agy-01",
		To:    []core.Handle{h},
		Check: false,
		Args:  []string{"--kind", "todo", "--priority", "normal", "--subject", "control", "--body", "go"},
	})
	if err != nil {
		t.Fatalf("seed narrator control: %v", err)
	}

	var adopted atomic.Bool
	origNow := e.Now
	e.Now = func() time.Time {
		if adopted.CompareAndSwap(false, true) {
			done := make(chan error, 1)
			go func() {
				term.mu.Lock()
				term.label = "orchestrator | goal"
				term.mu.Unlock()
				_, aerr := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-race", AgentPID: os.Getpid()})
				done <- aerr
			}()
			if aerr := <-done; aerr != nil {
				t.Errorf("concurrent adopt: %v", aerr)
			}
		}
		return origNow()
	}

	kept, err := e.admit(ctx, rec)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if !adopted.Load() {
		t.Fatal("setup: expected quarantineFenced hook to trigger Adopt")
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, h); len(q) != 0 {
		t.Fatalf("allowed OpControl %s was quarantined: %v", sent.ID, q)
	}
	assertNoQuarantineReason(t, e, h, sent.ID)
}
