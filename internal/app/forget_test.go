package app

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// occupy gives h the state an occupant leaves behind: its announcement
// ledger, sent cursor, inject log, titles, task note, turn and turn error,
// a queued window note, and its activity recency.
func occupy(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	at := time.Now()
	for _, err := range []error{
		e.Store.SetAnnounced(h, []string{"m1"}, at),
		e.Store.SetSentCursor(h, "m0"),
		e.Store.RecordInject(h, core.Outcome{Progress: core.Accepted}, at),
		e.Store.SetTitlesShown(h, map[string]string{"s-old": "old task"}),
		e.Store.SetTitleState(h, core.TitleState{Desired: "old task"}),
		e.Store.SetTaskAsked(h, "s-old"),
		e.Store.PutTurnError(h, store.TurnError{At: at, By: "test"}),
		e.Store.PutTurn(h, store.TurnRecord{Seq: 1, Phase: core.TurnIdle, At: at}),
		e.Store.AddWindowNote(h, "claude-02 joined your window"),
		e.Store.TouchActivity(h, at),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if left := occupantFiles(t, e, h); len(left) < 10 {
		t.Fatalf("setup: the occupant's state is %v", left)
	}
}

// occupantFiles are the files under the adapter's home named for h, other
// than what amq owns (its mailbox and quarantine, under the amq root) and
// lock files.
func occupantFiles(t *testing.T, e Env, h core.Handle) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(e.Paths.Home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == e.Paths.Root() {
				return filepath.SkipDir
			}
			return nil
		}
		name := strings.TrimPrefix(d.Name(), ".")
		if strings.HasSuffix(name, ".lock") || (name != string(h) && !strings.HasPrefix(name, string(h)+".")) {
			return nil
		}
		rel, _ := filepath.Rel(e.Paths.Home, path)
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func departedLongAgo(h core.Handle, reason string, unfinished bool) seed {
	long := time.Now().Add(-ReserveFor - time.Hour)
	return seed{Handle: h, Kind: core.Codex, Server: fakeServer, BlockID: "block:" + string(h), SessionID: "session:s", WindowID: "window:1",
		AdoptedAt: long, DepartedAt: &long, DepartReason: reason, Departing: unfinished}
}

// Collection forgets a handle past its reservation with every trace of its
// occupant, so a new agent given the handle hears none of the old one's
// window notes and is not taken for the one the user spoke to last.
func TestAReusedHandleGetsNoOldNotesOrActivity(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	add(t, e, departedLongAgo("codex-05", store.DepartSessionEnd, false))
	occupy(t, e, "codex-05")
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if hasIdentity(e, "codex-05") {
		t.Fatal("a finished departure past its reservation was kept")
	}
	if left := occupantFiles(t, e, "codex-05"); len(left) != 0 {
		t.Fatalf("forgetting left the occupant's state: %v", left)
	}
	add(t, e, seed{Handle: "codex-05", Kind: core.Codex, Server: fakeServer, BlockID: "block:new", SessionID: "session:t", WindowID: "window:2", AdoptedAt: time.Now()})
	if notes, err := e.Store.TakeWindowNotes("codex-05"); err != nil || len(notes) != 0 {
		t.Fatalf("the new agent of codex-05 got the old one's notes: %q %v", notes, err)
	}
	if at, ok, err := e.Store.ActivityAt("codex-05"); err != nil || ok {
		t.Fatalf("the new agent of codex-05 has the old one's activity (%v at %v): %v", ok, at, err)
	}
}

// A forget that fails part-way keeps the identity, so the next collection
// pass forgets what is left; nothing removed is ever orphaned behind a
// missing identity.
func TestAPartialForgetIsResumed(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	add(t, e, departedLongAgo("codex-05", store.DepartSessionEnd, false))
	occupy(t, e, "codex-05")
	// The ledger cannot be removed while a directory with a file in it
	// stands in its place.
	ledger := filepath.Join(e.Paths.Home, "ledger", "codex-05.json")
	if err := os.Remove(ledger); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ledger, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err == nil {
		t.Fatal("a forget that could not remove the ledger reported nothing")
	}
	if !hasIdentity(e, "codex-05") {
		t.Fatal("a failed forget removed the identity, so nothing will remove what it left")
	}
	if err := os.RemoveAll(ledger); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if hasIdentity(e, "codex-05") {
		t.Fatal("the next pass did not finish the forget")
	}
	if left := occupantFiles(t, e, "codex-05"); len(left) != 0 {
		t.Fatalf("the resumed forget left the occupant's state: %v", left)
	}
}

// The roster's forget, for a handle of a closed Epic, is as complete as
// collection's.
func TestARosterSweepForgetsEveryTraceOfTheOccupant(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	past := time.Now().Add(-time.Hour)
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: fakeServer, BlockID: "block:codex-02", SessionID: "session:closed",
		AdoptedAt: past, DepartedAt: &past, DepartReason: store.DepartEpicClosed})
	occupy(t, e, "codex-02")
	rep, err := e.SweepRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Forgotten) != 1 || hasIdentity(e, "codex-02") {
		t.Fatalf("the closed Epic's handle was not forgotten: %+v", rep)
	}
	if left := occupantFiles(t, e, "codex-02"); len(left) != 0 {
		t.Fatalf("the roster's forget left the occupant's state: %v", left)
	}
}
