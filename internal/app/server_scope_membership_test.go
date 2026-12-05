package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// otherServer is a second Rex server whose session and block ids equal the
// first's: Rex mints ids per server, so only the server tells them apart.
const otherServer = "unix:///other.sock"

// Membership: a turn error goes to a peer in the agent's own session, and an
// agent of the same session id on another server is no peer of it.
func TestATurnErrorIsNeverRoutedToAnotherServersSession(t *testing.T) {
	e, _, _, _, _, desktop := healthWorld(t)
	failing := claude04(t, e)
	for _, h := range []core.Handle{"orch-01", "codex"} {
		if err := unplant(e.Store, h); err != nil {
			t.Fatal(err)
		}
	}
	add(t, e, seed{Handle: "codex-77", Kind: core.Codex, Server: otherServer, BlockID: "block:g",
		SessionID: failing.SessionID, WindowID: failing.WindowID, AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(-time.Hour), FirstAdoptedAt: e.Now().Add(-time.Hour)})
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "codex-77"); err != nil {
		t.Fatal(err)
	}
	failure := HookInput{SessionID: "sid-c4", AgentPID: 42, Error: "rate_limit"}
	if _, err := e.Hook(context.Background(), EventStopFailure, core.Claude, Location{Server: fakeServer, Block: "block:c"}, failure); err != nil {
		t.Fatal(err)
	}
	if got := inboxOf(t, e, "codex-77"); len(got) != 0 {
		t.Fatalf("claude-04's turn error on %s was mailed to codex-77 on %s: %v", fakeServer, otherServer, got)
	}
	if len(*desktop) != 1 || !strings.Contains((*desktop)[0], "claude-04: turn_error") {
		t.Fatalf("with no peer on its own server the user hears it: desktop %v", *desktop)
	}
}

// Notices: the notice of mail left unread by a departed agent names who now
// runs in its pane and who is beside the sender, from the sender's server
// only. Another server's agent in a block and session of the same ids is
// neither.
func TestAnUndeliveredNoticeNamesOnlyItsOwnServersAgents(t *testing.T) {
	e := realAmqEnv(t, sameWindow("block:a", "block:b"))
	sender := adoptIn(t, e, "block:a", "s-sender", 0)
	left := adoptIn(t, e, "block:b", "s-left", 0)
	depart(t, e, "block:b", "s-left")
	add(t, e, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:b",
		SessionID: sender.SessionID, WindowID: "window:w", AgentPID: os.Getpid(), AdoptedAt: e.Now()})

	sendMail(t, e, sender.Handle, left.Handle)
	r := afterTool(t, e, sender)
	if !strings.Contains(r.Notice, "mail to "+string(left.Handle)) {
		t.Fatalf("the sender was not told its mail went unread: %q", r.Notice)
	}
	if strings.Contains(r.Notice, "pi-77") {
		t.Errorf("the notice names pi-77 of %s as an agent of %s: %q", otherServer, fakeServer, r.Notice)
	}
}

// Admission: a personal agent starting in a Hub directory is admitted to a
// session of its own server that holds no worker, though a worker runs on
// another server in a session of the same id.
func TestAdmissionCountsOnlyTheSessionsOwnServer(t *testing.T) {
	e, term, _ := hubWorld(t)
	add(t, e, seed{Handle: "codex-77", Kind: core.Codex, Role: implementerRole, Server: otherServer, BlockID: "block:z",
		SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	hookAs(t, e, term, "block:a", "personal-1", "", HookInput{})
	me, ok, err := e.agentAt("block:a")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || me.Role != core.PersonalRole || me.SessionID != "session:s" {
		t.Fatalf("the agent in the Hub directory was not admitted as personal (adopted %v, role %q): a worker of %s counted in %s's session", ok, me.Role, otherServer, fakeServer)
	}
	p, ok, err := e.Store.SessionPolicy("session:s")
	if err != nil || !ok || !p.Hub() || p.Server != fakeServer {
		t.Errorf("session:s on %s is not a Hub's: %+v %v %v", fakeServer, p, ok, err)
	}
}

// Revive link: an Epic is linked only by a link to the Epic on its own
// server. A link to another server's session of the same id says nothing
// about it.
func TestReviveIsLinkedOnlyByALinkToItsOwnServer(t *testing.T) {
	w := newReviveWorld(t)
	own := core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, Epic: core.SessionKey{Server: fakeServer, SessionID: reviveSess}}
	if existed, err := w.e.Store.DeleteLink(own); err != nil || !existed {
		t.Fatalf("the world's own link: %v %v", existed, err)
	}
	// The personal agent reviving keeps a link, to the Epic of the same id
	// on the other server: a personal agent may link Epics on any server.
	elsewhere := core.Link{Personal: own.Personal, Epic: core.SessionKey{Server: otherServer, SessionID: reviveSess}, CreatedAt: time.Now()}
	if err := w.e.Store.PutLink(elsewhere); err != nil {
		t.Fatal(err)
	}
	res, err := w.revive(ReviveRequest{OpID: "me:revive#link", Asked: "把 Epic 恢复起来", DryRun: true})
	if err != nil {
		t.Fatalf("revive: %v\n%s", err, w.diag)
	}
	if res.Linked {
		t.Errorf("the Epic %s on %s reads as linked by a link to %s on %s", reviveSess, fakeServer, reviveSess, otherServer)
	}
}
