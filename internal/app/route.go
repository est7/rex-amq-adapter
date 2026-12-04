package app

import (
	"context"
	"fmt"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// A Hub's personal agents share its Epics (C26), so a narrator's mail goes
// to whichever of them is with the user, not to the one tab that opened the
// Epic: resolved when it is sent (routeNarratorMail), and delivered again
// when the personal agent it waits for departs or is collected
// (redeliverFrom), or, with none live then, when the next one of the Hub is
// adopted (redeliverPending). Delivery is at least once, deduplicated by the
// original message's id; historical provenance is never rewritten.

// TouchActivity records that the user spoke to personal agent rec now (its
// user-prompt-submit hook): what makes it the Hub's most recent. A failure
// only leaves the recency older, so it is reported, never returned.
func (e Env) touchActivity(rec agent) {
	if rec.Role != core.PersonalRole {
		return
	}
	if err := e.Store.TouchActivity(rec.Handle, e.Now()); err != nil {
		fmt.Fprintf(Diagnostics, "record the activity of %s: %v\n", rec.Handle, err)
	}
}

// recency is when personal agent r was last known to be with the user: its
// last prompt, or when its lease was taken, whichever is later.
func (e Env) recency(r agent) time.Time {
	at := r.adoptedAt()
	if a, ok, err := e.Store.ActivityAt(r.Handle); err == nil && ok && a.After(at) {
		at = a
	}
	return at
}

// reachable reports whether personal agent r runs (a valid lease) where
// Rex still shows its block.
func (e Env) reachable(ctx context.Context, r agent) bool {
	if !r.Live() || r.Role != core.PersonalRole || !placed(r) {
		return false
	}
	on := e.Rex
	if e.RexOn != nil && r.Server != "" {
		on = e.RexOn(r.Server)
	}
	_, err := on.InspectBlock(ctx, r.BlockID)
	return err == nil
}

// mostRecent is the candidate of the latest recency, ties going to the
// lexicographically first handle; ok is false with no candidate.
func (e Env) mostRecent(cands []agent) (best agent, ok bool) {
	var bestAt time.Time
	for _, r := range cands {
		at := e.recency(r)
		if !ok || at.After(bestAt) || at.Equal(bestAt) && r.Handle < best.Handle {
			best, bestAt, ok = r, at, true
		}
	}
	return best, ok
}
