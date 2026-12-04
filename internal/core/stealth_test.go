package core

import (
	"slices"
	"testing"
	"time"
)

// A personal agent is nobody's mate and never stands in to report a
// stopped goal; its own departure is nobody's mail. An Epic's lead leaving
// is told to a worker beside it, and a worker leaving to the lead.
func TestStealthInSessionPolicy(t *testing.T) {
	windowOf := map[string]string{"b:o": "w", "b:i": "w", "b:p": "w"}
	lead := Peer{Handle: "claude-01", Kind: Claude, Role: "implementer", Block: "b:o", Lead: true}
	impl := Peer{Handle: "claude-02", Kind: Claude, Role: "implementer", Block: "b:i"}
	pers := Peer{Handle: "codex-04", Kind: Codex, Role: PersonalRole, Block: "b:p"}
	mates := SessionMates("b:i", windowOf, []Peer{lead, pers})
	if len(mates) != 1 || mates[0].Handle != lead.Handle {
		t.Fatalf("mates of a worker: %+v", mates)
	}
	if !Stealth(PersonalRole) || !Stealth(ConsultantRole) || Stealth("implementer") || Stealth("architect") || Stealth("") {
		t.Fatal("Stealth covers exactly the personal agent and the consultant")
	}
	if to, _, _ := DepartureMail(pers, "sess", []Peer{lead, impl}); len(to) != 0 {
		t.Fatalf("a personal agent's departure was mailed to %v", to)
	}
	to, _, body := DepartureMail(lead, "", []Peer{pers, impl})
	if !slices.Equal(to, []Handle{impl.Handle}) || body == "" {
		t.Fatalf("reporting peer: %v", to)
	}
	if to, _, _ := DepartureMail(lead, "", []Peer{pers}); len(to) != 0 {
		t.Fatalf("a personal agent was asked to report a stopped goal: %v", to)
	}
	if to, _, _ := DepartureMail(impl, "", []Peer{pers, lead}); !slices.Equal(to, []Handle{lead.Handle}) {
		t.Fatalf("departure mail went to %v", to)
	}
}

// A session's pulse digest is order-independent and sees a change.
func TestSessionPulseDigest(t *testing.T) {
	a := PulseMember{Handle: "claude-01", Role: "implementer", Live: true, Task: "plan", LastMail: "m1"}
	b := PulseMember{Handle: "codex-02", Role: "reviewer", Live: true, LastMail: "m0", Attention: []string{"y@2", "x@1"}}
	p := SessionPulse{Members: []PulseMember{a, b}}
	q := SessionPulse{Members: []PulseMember{{Handle: b.Handle, Role: b.Role, Live: true, LastMail: "m0", Attention: []string{"x@1", "y@2"}}, a}}
	if p.Digest() != q.Digest() {
		t.Fatal("the pulse depends on order")
	}
	handedBack := a
	handedBack.HandBack = "2026-11-15T10:00:00Z"
	if p.Digest() == (SessionPulse{Members: []PulseMember{handedBack, b}}).Digest() {
		t.Fatal("the digest does not see the hand-back")
	}
}

// The hook hold is amq's: arrival plus the priority's hold, urgent and
// future-dated mail at once, and a cohort due at its earliest message.
func TestDoorbellHoldUntil(t *testing.T) {
	now := time.Date(2026, 11, 12, 3, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name  string
		fresh []Waiting
		held  bool
		until time.Time
	}{
		{"nothing waits", nil, false, time.Time{}},
		{"normal inside its hold", []Waiting{{Priority: PriorityNormal, Arrived: ago(30 * time.Second)}}, true, now.Add(90 * time.Second)},
		{"missing priority is normal", []Waiting{{Arrived: ago(30 * time.Second)}}, true, now.Add(90 * time.Second)},
		{"normal past its hold", []Waiting{{Priority: PriorityNormal, Arrived: ago(3 * time.Minute)}}, false, now.Add(-time.Minute)},
		{"low holds longer", []Waiting{{Priority: PriorityLow, Arrived: ago(3 * time.Minute)}}, true, now.Add(7 * time.Minute)},
		{"urgent skips the hold", []Waiting{{Priority: PriorityLow, Arrived: ago(time.Second)}, {Priority: PriorityUrgent, Arrived: ago(time.Second)}}, false, now},
		{"future-dated mail is not held", []Waiting{{Priority: PriorityNormal, Arrived: now.Add(time.Hour)}}, false, now},
		{"the earliest deadline rules", []Waiting{{Priority: PriorityLow, Arrived: ago(time.Minute)}, {Priority: PriorityNormal, Arrived: ago(time.Minute)}}, true, now.Add(time.Minute)},
	} {
		until, held := HoldUntil(c.fresh, 2*time.Minute, 10*time.Minute, now)
		if held != c.held || !until.Equal(c.until) {
			t.Errorf("%s: held %v until %v, want %v until %v", c.name, held, until, c.held, c.until)
		}
	}
	if _, held := HoldUntil([]Waiting{{Priority: PriorityNormal, Arrived: now}}, 0, 0, now); held {
		t.Error("no hold configured holds nothing")
	}
}
