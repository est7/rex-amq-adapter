package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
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

// soleLeadLeftUnsettled is leadLeftUnsettled with no other member live, so
// the finisher mails nobody and its clock reads are its own.
func soleLeadLeftUnsettled(t *testing.T, e Env) agent {
	t.Helper()
	for _, h := range []core.Handle{"codex-02", "codex-03"} {
		if err := unplant(e.Store, h); err != nil {
			t.Fatal(err)
		}
	}
	leadLeftUnsettled(t, e)
	return recordOf(t, e, "codex-01")
}

// A force-close that commits while the lead's departure is being finished,
// before it decides whether to tell the Hub, leaves the Hub untold.
func TestACloseBeforeTheLeadDepartureIsKeptTellsTheHubNothing(t *testing.T) {
	ctx := context.Background()
	e, key, hub := attentionWorld(t)
	departed := soleLeadLeftUnsettled(t, e)
	finisher := e
	closed := false
	finisher.Now = func() time.Time {
		if !closed {
			closed = true
			res, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: key.SessionID, Force: true, Asked: "close the test Epic"})
			if err != nil || !res.Changed || res.LifecycleState != store.EpicClosed {
				t.Fatalf("setup: close: %+v %v", res, err)
			}
		}
		return e.Now()
	}
	if err := finisher.finishDeparture(ctx, departed); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("a lead_departed was kept after the close committed: rows %d, rings %d", len(rows), rings)
	}
}

// A close cannot commit between the finisher's check that the Epic is open
// and the lead_departed it keeps: the close waits for the entry, which then
// stays as history from before the close.
func TestACloseCannotCommitBetweenTheOpenCheckAndTheLeadDeparted(t *testing.T) {
	ctx := context.Background()
	e, key, hub := attentionWorld(t)
	departed := soleLeadLeftUnsettled(t, e)
	finisher := e
	calls := 0
	var inWindow error = errors.New("no close was tried")
	finisher.Now = func() time.Time {
		// The first read dates the entry; the second is taken for the entry
		// itself, after the open check.
		if calls++; calls == 2 {
			short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			_, inWindow = e.CloseEpicFor(short, Operator{}, CloseRequest{Session: key.SessionID, Force: true, Asked: "close the test Epic"})
		}
		return e.Now()
	}
	if err := finisher.finishDeparture(ctx, departed); err != nil {
		t.Fatal(err)
	}
	rows, _ := attentionRows(t, e, hub)
	if inWindow == nil && len(rows) != 0 {
		t.Fatalf("a close committed between the open check and the entry, and the entry was kept: rows %+v", rows)
	}
	if len(rows) != 1 {
		t.Fatalf("an open Epic's lead departure: rows %+v, want one lead_departed", rows)
	}
	if res, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: key.SessionID, Force: true, Asked: "close the test Epic"}); err != nil || res.LifecycleState != store.EpicClosed {
		t.Fatalf("the close after the entry: %+v %v", res, err)
	}
	if rows, _ := attentionRows(t, e, hub); len(rows) != 1 {
		t.Fatalf("the entry from before the close did not stay as history: rows %+v", rows)
	}
}
