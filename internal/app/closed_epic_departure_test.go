package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/store"
)

// leadLeftUnsettled releases the lead's lease as departed and leaves the
// departure unfinished, as a SessionEnd whose settling ran out of time does.
func leadLeftUnsettled(t *testing.T, e Env) agent {
	t.Helper()
	lead := recordOf(t, e, "codex-01")
	if _, released, err := e.releaseBound(context.Background(), lead, store.DepartSessionEnd); err != nil || !released {
		t.Fatalf("setup: release the lead: released=%v %v", released, err)
	}
	if p := recordOf(t, e, "codex-01").departure(); p == nil || !p.Unfinished {
		t.Fatalf("setup: the lead's departure %+v, want unfinished", p)
	}
	return lead
}

// A lead departure settled after its Epic was force-closed tells the Hub
// nothing: `epic revive` would refuse a closed Epic, so a lead_departed
// row saying it brings the lead back is false. The departure is finished
// all the same.
func TestAForcedClosedEpicGetsNoLeadDeparted(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	leadLeftUnsettled(t, e)
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("setup: the Epic's lifecycle: %v %v", ok, err)
	}
	lc.Advance(store.EpicClosed, e.Now())
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("a closed Epic was told its lead left: rows %+v, rings %d", rows, rings)
	}
	if p := recordOf(t, e, "codex-01").departure(); p == nil || p.Unfinished {
		t.Fatalf("the lead's departure was not finished: %+v", p)
	}
}

// A lifecycle that cannot be read is not a closed one: the lead's departure
// stays unfinished, its notice still owed, until the lifecycle reads.
func TestALifecycleReadFailureIsNotClosure(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	leadLeftUnsettled(t, e)
	path := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err == nil {
		t.Fatal("collection hid an unreadable lifecycle")
	}
	if p := recordOf(t, e, "codex-01").departure(); p == nil || !p.Unfinished {
		t.Fatalf("an unreadable lifecycle finished the lead's departure: %+v", p)
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rows[0].Subject != attentionLeadLeft || rings != 1 {
		t.Fatalf("an open Epic's lead departure: rows %+v, rings %d; want one lead_departed and one ring", rows, rings)
	}
}
