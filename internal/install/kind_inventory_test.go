package install

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// installedHooks is what setup must write into a kind's hook file: check
// fails t unless body holds that kind's own hook vocabulary, calling bin.
var installedHooks = map[core.Kind]func(t *testing.T, body, bin string){
	core.Claude: func(t *testing.T, body, bin string) {
		installedEvents(t, body, nil, bin, "SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "StopFailure", "SessionEnd")
	},
	core.Codex: func(t *testing.T, body, bin string) {
		installedEvents(t, body, nil, bin, "SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd")
	},
	core.Agy: func(t *testing.T, body, bin string) {
		installedEvents(t, body, []string{skillName}, bin, "SessionStart", "PreInvocation", "Stop")
	},
	// Pi's hooks are an extension: a module that calls the adapter from
	// Pi's own events.
	core.Pi: func(t *testing.T, body, bin string) {
		for _, want := range []string{`const BIN = "` + bin + `";`, "export default", `pi.on("session_start"`, `pi.on("agent_before_settle"`} {
			if !strings.Contains(body, want) {
				t.Errorf("the extension lacks %s", want)
			}
		}
	},
}

// installedEvents checks body is a JSON hook file whose events (under "hooks",
// or under the group at path) are exactly events, each calling bin.
func installedEvents(t *testing.T, body string, path []string, bin string, events ...string) {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	if path == nil {
		path = []string{"hooks"}
	}
	for _, p := range path {
		next, ok := root[p].(map[string]any)
		if !ok {
			t.Fatalf("no %s in %s", p, body)
		}
		root = next
	}
	var got []string
	for ev, v := range root {
		got = append(got, ev)
		if b, _ := json.Marshal(v); !strings.Contains(string(b), bin) {
			t.Errorf("%s does not call %s: %s", ev, bin, b)
		}
	}
	slices.Sort(got)
	want := slices.Clone(events)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// Every kind of the inventory (core.Kinds) is installable exactly once: setup
// in an empty home writes its skill and its own hook vocabulary
// (installedHooks); a kind outside the inventory installs nothing.
func TestKindInventoryInstalls(t *testing.T) {
	const bin = "/opt/test/rex-amq-adapter"
	for _, k := range core.Kinds() {
		check, ok := installedHooks[k]
		if !ok {
			t.Errorf("%s: no expected hooks", k)
			continue
		}
		t.Run(string(k), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			for _, v := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR"} {
				t.Setenv(v, "")
			}
			agents, err := Agents([]core.Kind{k})
			if err != nil || len(agents) != 1 {
				t.Fatalf("%+v %v", agents, err)
			}
			items, err := Setup(agents, Options{SelfBin: bin})
			if err != nil {
				t.Fatal(err)
			}
			var kinds []string
			for _, it := range items {
				kinds = append(kinds, it.Kind)
			}
			if !slices.Contains(kinds, "skill") || !slices.Contains(kinds, "hook") {
				t.Errorf("setup items %q", kinds)
			}
			b, err := os.ReadFile(agents[0].HookFile)
			if err != nil {
				t.Fatal(err)
			}
			check(t, string(b), bin)
		})
	}
	all, err := Agents(nil)
	if err != nil || len(all) != len(core.Kinds()) {
		t.Errorf("%d install entries for %d kinds: %v", len(all), len(core.Kinds()), err)
	}
	if got, err := Agents([]core.Kind{"bogus"}); err != nil || len(got) != 0 {
		t.Errorf("an unknown kind installs as %+v %v", got, err)
	}
}
