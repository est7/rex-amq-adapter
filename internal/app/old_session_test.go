package app

import (
	"os"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// An Epic the adapter opened before the narrator retired keeps its lead: its
// policy names lead_role orchestrator, and the orchestrator it claimed still
// leads (sessionLead), while its idle narrator and a later orchestrator do
// not. One whose lead was never claimed is led by its first unsummoned
// orchestrator.
func TestAnEpicOpenedBeforeTheNarratorRetiredKeepsItsLead(t *testing.T) {
	for _, claimed := range []bool{true, false} {
		term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
		e := realAmqEnv(t, term)
		p := epicPolicy("session:old", fakeServer, "", "claude-90", e.Now())
		p.LeadRole = "orchestrator"
		if claimed {
			p.LeadHandle = "claude-01"
		}
		if err := e.Store.PutSessionPolicy(p); err != nil {
			t.Fatal(err)
		}
		for _, r := range []seed{
			{Handle: "claude-01", Role: "orchestrator", BlockID: "block:o"},
			{Handle: "agy-02", Role: "narrator", BlockID: "block:n"},
			{Handle: "codex-03", Role: implementerRole, BlockID: "block:w", Parent: "claude-01"},
		} {
			r.Kind, r.Server, r.SessionID, r.AgentPID, r.AdoptedAt = core.Claude, fakeServer, "session:old", os.Getpid(), e.Now()
			add(t, e, r)
		}
		for h, want := range map[core.Handle]bool{"claude-01": true, "agy-02": false, "codex-03": false} {
			if got, err := e.sessionLead(recordOf(t, e, h)); err != nil || got != want {
				t.Errorf("claimed %v: sessionLead(%s) = %v %v, want %v", claimed, h, got, err, want)
			}
		}
	}
}
