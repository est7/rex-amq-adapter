package transcript

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// Every kind of the inventory (core.Kinds) has a transcript reader, under
// its own harness directory; Cwd is documented as unsupported for the kinds
// whose transcript names no working directory (Pi, Antigravity). A kind
// outside the inventory has no transcript to read.
func TestKindInventoryTranscripts(t *testing.T) {
	dirs := core.Dirs{Claude: "/h/claude", Codex: "/h/codex", Pi: "/h/pi", AgyCLI: "/h/agy"}
	noCwd := []core.Kind{core.Pi, core.Agy}
	for _, k := range core.Kinds() {
		p := pattern(dirs, k, "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
		if p == "" || !strings.HasPrefix(p, "/h/") || !strings.Contains(p, "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b") {
			t.Errorf("%s: transcript pattern %q", k, p)
		}
		if slices.Contains(noCwd, k) {
			if got := Cwd(context.Background(), dirs, k, "s"); got != "" {
				t.Errorf("%s: cwd %q, documented as unsupported", k, got)
			}
		}
	}
	if p := pattern(dirs, "bogus", "s"); p != "" {
		t.Errorf("an unknown kind's transcript pattern %q", p)
	}
	if _, ok, err := Read(context.Background(), dirs, "bogus", "s", 1); ok || err != nil {
		t.Errorf("an unknown kind's transcript read: %v %v", ok, err)
	}
}
