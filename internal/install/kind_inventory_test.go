package install

import (
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// Every kind of the inventory (core.Kinds) is installable exactly once, with
// a hook vocabulary (a hook file: Claude Code's and Codex's hook events,
// Antigravity's hooks, Pi's extension) and a skill; a kind outside the
// inventory is not.
func TestKindInventoryInstalls(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	all, err := Agents(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range core.Kinds() {
		var n int
		for _, a := range all {
			if a.Kind != k {
				continue
			}
			n++
			if a.HookFile == "" || a.SkillDir == "" || a.Name == "" {
				t.Errorf("%s: %+v", k, a)
			}
		}
		if n != 1 {
			t.Errorf("%s: %d install entries", k, n)
		}
	}
	if len(all) != len(core.Kinds()) {
		t.Errorf("%d install entries for %d kinds", len(all), len(core.Kinds()))
	}
	if got, err := Agents([]core.Kind{"bogus"}); err != nil || len(got) != 0 {
		t.Errorf("an unknown kind installs as %+v %v", got, err)
	}
	for _, k := range []core.Kind{core.Claude, core.Codex} {
		if len(hookEventsFor(k)) == 0 {
			t.Errorf("%s: no hook events", k)
		}
	}
}
