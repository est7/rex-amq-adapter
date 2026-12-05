package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/rex"
)

// Black-box regressions of the detection boundary (OWL-37 goal 02). They use
// only entry points whose shape predates internal/detect, so the same file
// replays against the base and fails there at its assertion.

func regressionFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "detect", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A launcher knows the harness it started, so the pane is judged by that
// harness's profile from its first look: a Claude or Codex pane at its empty
// prompt whose transcript quotes a trust dialog is no trust screen.
func TestALaunchedPaneQuotingATrustPhraseIsNoTrustScreen(t *testing.T) {
	for kind, vt := range map[core.Kind]string{
		core.Claude: "synthetic-claude-empty-quoting-trust.ansi",
		core.Codex:  "synthetic-codex-empty-quoting-trust.ansi",
	} {
		term := &agyTerm{fakeTerm: &fakeTerm{}, block: block, vt: regressionFixture(t, vt)}
		e := fixture(t, term.fakeTerm)
		e.Rex, e.RexOn = term, func(string) Terminal { return term }
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		_, s, err := e.AwaitConsult(ctx, ConsultResult{Block: block, Harness: kind})
		cancel()
		if err != nil || s.Status != core.StartupTimeout {
			t.Errorf("%s: startup %+v %v, want a timeout and no trust_screen", kind, s, err)
		}
	}
}

// Real agy captures carry OSC 8 hyperlinks; inside an empty box they are no
// draft, so the doorbell is typed, with or without agy's passive Approve plan.
func TestAnOSCSequenceInAnEmptyAgyBoxTakesTheDoorbell(t *testing.T) {
	vt := regressionFixture(t, "synthetic-agy-empty-osc8.ansi")
	for name, st := range map[string]rex.Status{
		"idle":                 {State: "idle", App: "antigravity"},
		"passive Approve plan": {State: "blocked", Kind: "permission", App: "antigravity", EffectiveApp: "antigravity", Msg: "Approve plan"},
	} {
		e, term := agyEnv(t, core.Agy, st, vt, "m1")
		if o := inject(e); o.Progress != core.Accepted || len(term.writes) != 1 {
			t.Errorf("%s: %+v, %d writes; want the doorbell typed", name, o, len(term.writes))
		}
	}
}
