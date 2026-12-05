package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/rex"
)

// A departed record is the previous agent's: the block is being reused and
// the one awaited has not been adopted yet.
func TestAwaitDoesNotTakeADepartedRecordForAdoption(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := fixture(t, term)
	recs, err := e.agents()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records: %v %v", recs, err)
	}
	rec := seedOf(recs[0])
	now := e.Now()
	rec.DepartedAt = &now
	if err := putSeed(e.Store, rec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	got, err := e.AwaitStartup(ctx, rec.BlockID, rec.Kind)
	if err != nil || got.Status != core.StartupTimeout {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// F8 by screen: a Codex pane stopped on "Hooks need review" ends the wait
// at once as trust_screen, and the note names the fix (/hooks, the user's)
// instead of a generic dialog.
func TestAwaitReportsCodexHooksNeedReview(t *testing.T) {
	term := &fakeTerm{state: "idle", box: "Hooks need review  1 hook is new or changed."}
	e := fixture(t, term)
	recs, err := e.agents()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records: %v %v", recs, err)
	}
	rec := seedOf(recs[0])
	now := e.Now()
	rec.DepartedAt = &now
	if err := putSeed(e.Store, rec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := e.AwaitStartup(ctx, rec.BlockID, rec.Kind)
	if err != nil || got.Status != core.StartupTrust || !strings.Contains(got.Note, "/hooks") || !strings.Contains(got.Note, "Hooks need review") {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// A bare `agent await` names no harness: the pane's OSC app does, and only
// when its app and effective app do not name two different harnesses.
func TestABareAwaitReadsATrustScreenOnlyForAnIdentifiedHarness(t *testing.T) {
	trust, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "synthetic-claude-trust-folder.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		st   rex.Status
		want core.StartupStatus
	}{
		"claude":    {rex.Status{State: "idle", App: "claude-code"}, core.StartupTrust},
		"ambiguous": {rex.Status{State: "idle", App: "claude-code", EffectiveApp: "codex"}, core.StartupTimeout},
		"unnamed":   {rex.Status{State: "idle"}, core.StartupTimeout},
	} {
		term := &fakeTerm{states: map[string]rex.Status{block: tc.st}, screens: map[string]string{block: string(trust)}}
		e := fixture(t, term)
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		s, err := e.AwaitStartup(ctx, block, "")
		cancel()
		if err != nil || s.Status != tc.want {
			t.Errorf("%s: %+v %v, want %s", name, s, err, tc.want)
		}
	}
}
