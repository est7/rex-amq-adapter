package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// Hub ring: an entry of a Hub rings the personal agents on that Hub's server.
// A personal agent of another server whose session has the id of the Hub's
// session is not one of them, though the policy kept under that id names the
// Hub.
func TestAHubEntryRingsNoAgentOfAnotherServersSessionOfTheSameID(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:p", Server: fakeServer,
		HubKey: core.NewHubKey(fakeServer, hub), CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: otherServer, BlockID: "block:p",
		SessionID: "session:p", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(time.Hour)})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-10"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordHandBack(ctx, Location{Block: "block:o"}, "## Review queue\nPR #9\n"); err != nil {
		t.Fatal(err)
	}
	rings := func(h core.Handle) (n int) {
		for _, m := range unreadMail(t, e, h) {
			if strings.Contains(m, `"subject": "notify hub:`) {
				n++
			}
		}
		return n
	}
	if own, other := rings("claude-09"), rings("claude-10"); own != 1 || other != 0 {
		t.Fatalf("the hand-back of %s rang its Hub's claude-09 %d time(s) and claude-10 of %s %d", key.SessionID, own, otherServer, other)
	}
}

// Park and tab follow: when an agent leaves a tab it shared, the tab follows
// the agent of its own server left in it. Another server's agent whose block
// has the id of one in the tab is not in it.
func TestATabFollowsOnlyItsOwnServersAgents(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a", "block:b")
	ctx := context.Background()
	a, _ := startPi(t, e, "block:a", "s1")
	startPi(t, e, "block:b", "s2")
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "fix login"); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:a",
		SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	if err := term.CloseBlock(ctx, "block:b"); err != nil {
		t.Fatal(err)
	}
	if err := e.Depart(ctx, Location{Block: "block:b"}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | fix login"; got != want {
		t.Errorf("after the park the tab shows %q, want %q: pi-77 of %s counted in window:1 of %s", got, want, otherServer, fakeServer)
	}
}

// Missing client: with no client for the server a record names, an operation
// on it is refused. The doorbell of an agent on another server is never typed
// into the block of the same id on the caller's server.
func TestADoorbellForAnotherServersAgentIsNeverTypedHere(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: core.Codex, Server: otherServer, BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	e.RexOn = nil // nothing reaches the other server; e.Rex is this one
	o := inject(e)
	f.mu.Lock()
	writes := append([]string(nil), f.writes...)
	f.mu.Unlock()
	if len(writes) != 0 || o.Progress == core.Accepted {
		t.Fatalf("the doorbell of codex on %s was typed into %s on %s: %q (%+v)", otherServer, block, fakeServer, writes, o)
	}
}
