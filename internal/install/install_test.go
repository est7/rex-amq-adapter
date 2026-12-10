package install

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/guide"
)

// A settings file with someone else's hooks and keys in a deliberate order.
const userSettings = `{
  "model": "opus",
  "hooks": {
    "Stop": [
      {"hooks": [{"type": "command", "command": "echo mine-stop", "timeout": 10}]},
      {"matcher": ".*", "hooks": [{"type": "command", "command": "echo second-stop"}]}
    ],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "rtk hook"}]}]
  },
  "env": {"A": "<&>"},
  "n": 1.50
}
`

func setup(t *testing.T) (dir string, agents []Agent) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	for _, d := range []string{".claude", ".codex"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".codex", "hooks.json"), []byte(userSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	agents, err := Agents([]core.Kind{core.Claude, core.Codex})
	if err != nil {
		t.Fatal(err)
	}
	return dir, agents
}

func changes(items []Item) string {
	var s []string
	for _, it := range items {
		s = append(s, it.Kind+"="+it.Change)
	}
	return strings.Join(s, ",")
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSetupIsIdempotentAndAppendOnly(t *testing.T) {
	dir, agents := setup(t)
	self := "/opt/x/rex-amq-adapter"
	items, err := Setup(agents, Options{SelfBin: self})
	if err != nil {
		t.Fatal(err)
	}
	if got := changes(items); got != "skill=created,hook=created,supervisor=created,tasks=created,skill=created,hook=created,supervisor=created,tasks=created" {
		t.Fatalf("first setup: %s", got)
	}
	codexPath := filepath.Join(dir, ".codex", "hooks.json")
	after := read(t, codexPath)

	root, err := parseObject([]byte(after))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(root.keys, ",") != "model,hooks,env,n" {
		t.Fatalf("top-level key order changed: %v", root.keys)
	}
	if !strings.Contains(after, `"A": "<&>"`) || !strings.Contains(after, `"n": 1.50`) {
		t.Fatalf("values were rewritten:\n%s", after)
	}
	events := root.vals["hooks"].(*object)
	stop := events.vals["Stop"].([]any)
	if len(stop) != 3 {
		t.Fatalf("Stop groups: %d", len(stop))
	}
	// Existing entries keep their positions; ours is appended.
	firstCmd := stop[0].(*object).vals["hooks"].([]any)[0].(*object).vals["command"]
	lastCmd := stop[2].(*object).vals["hooks"].([]any)[0].(*object).vals["command"]
	if firstCmd != "echo mine-stop" || lastCmd != hookCommand(self, "stop", core.Codex) {
		t.Fatalf("positions: first=%v last=%v", firstCmd, lastCmd)
	}
	for _, ev := range hookEvents {
		if _, ok := events.vals[ev.Name]; !ok {
			t.Errorf("event %s not installed", ev.Name)
		}
	}

	items, err = Setup(agents, Options{SelfBin: self})
	if err != nil {
		t.Fatal(err)
	}
	if got := changes(items); got != "skill=unchanged,hook=unchanged,supervisor=unchanged,tasks=unchanged,skill=unchanged,hook=unchanged,supervisor=unchanged,tasks=unchanged" {
		t.Fatalf("second setup: %s", got)
	}
	if read(t, codexPath) != after {
		t.Fatal("an unchanged setup rewrote the file")
	}
	st, _ := Status(agents, self)
	for _, it := range st {
		if it.State != "current" {
			t.Errorf("status %s %s: %s", it.Agent, it.Kind, it.State)
		}
	}
}

func TestMovedBinaryUpdatesInPlace(t *testing.T) {
	dir, agents := setup(t)
	if _, err := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"}); err != nil {
		t.Fatal(err)
	}
	st, _ := Status(agents, "/new/rex-amq-adapter")
	if st[0].State != "outdated" || st[1].State != "outdated" {
		t.Fatalf("moved binary: %+v", st)
	}
	items, err := Setup(agents, Options{SelfBin: "/new/rex-amq-adapter"})
	if err != nil || changes(items) != "skill=updated,hook=updated,supervisor=unchanged,tasks=unchanged,skill=updated,hook=updated,supervisor=unchanged,tasks=unchanged" {
		t.Fatalf("update: %s %v", changes(items), err)
	}
	after := read(t, filepath.Join(dir, ".codex", "hooks.json"))
	if strings.Contains(after, "/old/") {
		t.Fatal("old command left behind")
	}
	root, _ := parseObject([]byte(after))
	stop := root.vals["hooks"].(*object).vals["Stop"].([]any)
	if len(stop) != 3 {
		t.Fatalf("update must replace in place, not append: %d Stop groups", len(stop))
	}
}

func TestRemoveRestoresOnlyWhatSetupAdded(t *testing.T) {
	dir, agents := setup(t)
	codexPath := filepath.Join(dir, ".codex", "hooks.json")
	before, _ := parseObject([]byte(userSettings))
	want, _ := marshal(before)
	if _, err := Setup(agents, Options{SelfBin: "/opt/x/rex-amq-adapter"}); err != nil {
		t.Fatal(err)
	}
	items, err := Remove(agents, Options{SelfBin: "/opt/x/rex-amq-adapter"})
	if err != nil || changes(items) != "skill=removed,hook=removed,supervisor=kept,tasks=kept,skill=removed,hook=removed,supervisor=kept,tasks=kept" {
		t.Fatalf("remove: %s %v", changes(items), err)
	}
	if got := read(t, codexPath); got != string(want) {
		t.Fatalf("after remove:\n%s\nwant:\n%s", got, want)
	}
	if exists(filepath.Join(dir, ".claude", "skills", skillName)) {
		t.Fatal("skill directory left behind")
	}
	items, _ = Remove(agents, Options{SelfBin: "/opt/x/rex-amq-adapter"})
	if changes(items) != "skill=unchanged,hook=unchanged,supervisor=kept,tasks=kept,skill=unchanged,hook=unchanged,supervisor=kept,tasks=kept" {
		t.Fatalf("second remove: %s", changes(items))
	}
}

func TestForeignSkillIsKept(t *testing.T) {
	dir, agents := setup(t)
	foreign := filepath.Join(dir, ".claude", "skills", skillName, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(foreign), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("---\nname: rex-amq-adapter\n---\nmine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claude := agents[:1]
	items, err := Setup(claude, Options{SelfBin: "/opt/x/rex-amq-adapter"})
	if err != nil || items[0].Change != "conflict" || read(t, foreign) != "---\nname: rex-amq-adapter\n---\nmine\n" {
		t.Fatalf("setup over foreign: %+v %v", items, err)
	}
	items, _ = Remove(claude, Options{SelfBin: "/opt/x/rex-amq-adapter"})
	if items[0].Change != "kept" || !exists(foreign) {
		t.Fatalf("remove must keep a foreign skill: %+v", items)
	}
	items, err = Setup(claude, Options{SelfBin: "/opt/x/rex-amq-adapter", Force: true})
	if err != nil || items[0].Change != "updated" || !strings.Contains(read(t, foreign), stubMarker) {
		t.Fatalf("forced setup: %+v %v", items, err)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	dir, agents := setup(t)
	items, err := Setup(agents, Options{SelfBin: "/opt/x/rex-amq-adapter", DryRun: true})
	if err != nil || changes(items) != "skill=created,hook=created,supervisor=created,tasks=created,skill=created,hook=created,supervisor=created,tasks=created" {
		t.Fatalf("dry run: %s %v", changes(items), err)
	}
	if read(t, filepath.Join(dir, ".codex", "hooks.json")) != userSettings || exists(filepath.Join(dir, ".claude", "settings.json")) {
		t.Fatal("dry run changed files")
	}
}

func TestSymlinkedSettingsStayLinked(t *testing.T) {
	dir, agents := setup(t)
	target := filepath.Join(dir, "dotfiles", "settings.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, ".claude", "settings.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(agents[:1], Options{SelfBin: "/opt/x/rex-amq-adapter"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("settings symlink was replaced by a file")
	}
	if !strings.Contains(read(t, target), "session-start") {
		t.Fatal("hooks not written to the link target")
	}
}

func TestSelfPathIsValidated(t *testing.T) {
	_, agents := setup(t)
	for _, bad := range []string{"rex-amq-adapter", "/opt/it's/rex-amq-adapter", "/opt/x/other"} {
		if _, err := Setup(agents, Options{SelfBin: bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSkillDescriptionFitsTheValidator(t *testing.T) {
	if n := len([]rune(skillDescription)); n > 400 {
		t.Fatalf("description is %d characters", n)
	}
	if !strings.Contains(skillDescription, "AMQ: … unread from …") {
		t.Fatalf("description lacks new mail sentence trigger: %q", skillDescription)
	}
	for _, old := range []string{"unread message(s)", "AMQ doorbell", "you are <handle> in Rex"} {
		if strings.Contains(skillDescription, old) {
			t.Fatalf("description still carries old trigger %q: %q", old, skillDescription)
		}
	}
}

// Antigravity's hooks.json maps hook names to event handlers; someone else's
// group must survive every operation untouched.
const agyHooks = `{
  "orca-status": {
    "PreInvocation": [{"type": "command", "command": "echo orca", "timeout": 10}],
    "Stop": [{"type": "command", "command": "echo orca-stop", "timeout": 10}]
  }
}
`

func TestAgyHookGroup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := filepath.Join(dir, ".gemini", "config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg, "hooks.json")
	if err := os.WriteFile(path, []byte(agyHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	agents, err := Agents([]core.Kind{core.Agy})
	if err != nil || len(agents) != 1 || agents[0].HookFile != path || agents[0].SkillDir != filepath.Join(cfg, "skills", skillName) {
		t.Fatalf("agy paths: %+v %v", agents, err)
	}
	items, err := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"})
	if err != nil || changes(items) != "skill=created,hook=created,title=created" {
		t.Fatalf("setup: %s %v", changes(items), err)
	}
	root, _ := parseObject([]byte(read(t, path)))
	if strings.Join(root.keys, ",") != "orca-status,rex-amq-adapter" {
		t.Fatalf("groups: %v", root.keys)
	}
	ours := root.vals[skillName].(*object)
	if strings.Join(ours.keys, ",") != "SessionStart,PreInvocation,Stop" {
		t.Fatalf("events: %v", ours.keys)
	}
	cmd := ours.vals["PreInvocation"].([]any)[0].(*object).vals["command"]
	if cmd != hookCommand("/old/rex-amq-adapter", "pre-invocation", core.Agy) {
		t.Fatalf("command: %v", cmd)
	}
	if items, _ := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"}); changes(items) != "skill=unchanged,hook=unchanged,title=unchanged" {
		t.Fatalf("second setup: %s", changes(items))
	}
	if st, _ := Status(agents, "/new/rex-amq-adapter"); st[1].State != "outdated" {
		t.Fatalf("moved binary: %+v", st)
	}
	if items, err := Setup(agents, Options{SelfBin: "/new/rex-amq-adapter"}); err != nil || changes(items) != "skill=updated,hook=updated,title=updated" {
		t.Fatalf("update: %s %v", changes(items), err)
	}
	root, _ = parseObject([]byte(read(t, path)))
	if strings.Join(root.keys, ",") != "orca-status,rex-amq-adapter" || strings.Contains(read(t, path), "/old/") {
		t.Fatalf("update must replace the group in place: %v", root.keys)
	}
	if items, err := Remove(agents, Options{SelfBin: "/new/rex-amq-adapter"}); err != nil || changes(items) != "skill=removed,hook=removed,title=removed" {
		t.Fatalf("remove: %s %v", changes(items), err)
	}
	before, _ := parseObject([]byte(agyHooks))
	want, _ := marshal(before)
	if got := read(t, path); got != string(want) {
		t.Fatalf("after remove:\n%s\nwant:\n%s", got, want)
	}
}

func TestPiExtension(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dir, "piagent"))
	agents, err := Agents([]core.Kind{core.Codex, core.Pi})
	if err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "piagent", "extensions", "rex-amq-adapter.js")
	if agents[1].HookFile != ext || agents[1].SkillDir != agents[0].SkillDir {
		t.Fatalf("pi paths: %+v", agents[1])
	}
	items, err := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"})
	// The skill Codex and Pi share is installed once.
	if err != nil || changes(items) != "skill=created,hook=created,supervisor=created,tasks=created,hook=created" {
		t.Fatalf("setup: %s %v", changes(items), err)
	}
	body := read(t, ext)
	if !strings.Contains(body, `const BIN = "/old/rex-amq-adapter";`) || strings.Contains(body, "__REX_AMQ_ADAPTER__") {
		t.Fatalf("binary path not substituted:\n%s", body[:400])
	}
	if items, _ := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"}); changes(items) != "skill=unchanged,hook=unchanged,supervisor=unchanged,tasks=unchanged,hook=unchanged" {
		t.Fatalf("second setup: %s", changes(items))
	}
	if st, _ := Status(agents[1:], "/new/rex-amq-adapter"); st[1].State != "outdated" {
		t.Fatalf("moved binary: %+v", st)
	}
	if items, _ := Remove(agents, Options{SelfBin: "/new/rex-amq-adapter"}); changes(items) != "skill=removed,hook=removed,supervisor=kept,tasks=kept,hook=removed" || exists(ext) {
		t.Fatalf("remove: %s", changes(items))
	}

	// Someone's own extension of the same name is left alone.
	if err := os.WriteFile(ext, []byte("export default function () {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if items, _ := Setup(agents[1:], Options{SelfBin: "/x/rex-amq-adapter"}); items[1].Change != "conflict" {
		t.Fatalf("setup over a foreign extension: %+v", items)
	}
	if items, _ := Remove(agents[1:], Options{SelfBin: "/x/rex-amq-adapter"}); items[1].Change != "kept" || !exists(ext) {
		t.Fatalf("remove of a foreign extension: %+v", items)
	}
}

// Every hook the adapter answers has one installed timeout, and the adapter's
// budget stays inside it.
func TestEveryHookHasOneTimeoutAndABudgetInsideIt(t *testing.T) {
	for _, list := range [][]hookEvent{hookEvents, claudeHookEvents, agyHookEvents} {
		for _, ev := range list {
			if ev.Timeout == 0 {
				t.Errorf("%s has no timeout", ev.Event)
			}
		}
	}
	for event, secs := range hookTimeouts {
		b, ok := Budget(event)
		if !ok || b <= 0 || b >= time.Duration(secs)*time.Second {
			t.Errorf("%s: budget %v not inside %ds", event, b, secs)
		}
	}
	if _, ok := Budget("unknown"); ok {
		t.Error("unknown event has a budget")
	}
}

// A8: Setup installs StopFailure (stop-failure, timeout 3) for Claude Code,
// leaves StopFailure out of Codex's hooks.json, and installs Pi's outcome/error
// forwarding in agent_before_settle.
func TestClaudeGetsStopFailureWhileCodexDoesNotAndPiForwardsOutcome(t *testing.T) {
	dir, agents := setup(t)
	self := "/opt/x/rex-amq-adapter"
	if _, err := Setup(agents, Options{SelfBin: self}); err != nil {
		t.Fatal(err)
	}
	claudeRaw := read(t, filepath.Join(dir, ".claude", "settings.json"))
	claudeRoot, err := parseObject([]byte(claudeRaw))
	if err != nil {
		t.Fatal(err)
	}
	claudeHooks := claudeRoot.vals["hooks"].(*object)
	sfGroups, ok := claudeHooks.vals["StopFailure"].([]any)
	if !ok || len(sfGroups) != 1 {
		t.Fatalf("Claude StopFailure groups: %+v", claudeHooks.vals["StopFailure"])
	}
	sfEntry := sfGroups[0].(*object).vals["hooks"].([]any)[0].(*object)
	if sfEntry.vals["command"] != hookCommand(self, "stop-failure", core.Claude) || fmt.Sprint(sfEntry.vals["timeout"]) != "3" {
		t.Fatalf("Claude StopFailure entry: %+v", sfEntry.vals)
	}

	codexRaw := read(t, filepath.Join(dir, ".codex", "hooks.json"))
	codexRoot, err := parseObject([]byte(codexRaw))
	if err != nil {
		t.Fatal(err)
	}
	codexHooks := codexRoot.vals["hooks"].(*object)
	if _, has := codexHooks.vals["StopFailure"]; has {
		t.Fatalf("Codex must not receive StopFailure:\n%s", codexRaw)
	}

	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dir, "piagent"))
	piAgents, err := Agents([]core.Kind{core.Pi})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(piAgents, Options{SelfBin: self}); err != nil {
		t.Fatal(err)
	}
	piExt := read(t, piAgents[0].HookFile)
	for _, want := range []string{"event?.outcome", "error_message", `outcome === "error"`} {
		if !strings.Contains(piExt, want) {
			t.Fatalf("Pi extension missing %q:\n%s", want, piExt)
		}
	}
}

// agy's settings.json keeps the user's other keys in their order; the title
// block is added, updated in place when the binary moves (keeping the
// "enabled" agy writes for /title off), and removed again. Someone else's
// title command is never replaced or removed.
func TestAgyTitleCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, ".gemini", "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	const user = `{"model": "argon", "statusLine": {"type": "command", "command": "~/s.sh"}}`
	if err := os.WriteFile(settings, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	agents, err := Agents([]core.Kind{core.Agy})
	if err != nil || agents[0].TitleFile != settings {
		t.Fatalf("agy title file: %+v %v", agents, err)
	}
	if _, err := Setup(agents, Options{SelfBin: "/old/rex-amq-adapter"}); err != nil {
		t.Fatal(err)
	}
	root, _ := parseObject([]byte(read(t, settings)))
	if strings.Join(root.keys, ",") != "model,statusLine,title" {
		t.Fatalf("keys: %v", root.keys)
	}
	block := root.vals["title"].(*object)
	if block.vals["type"] != "command" || block.vals["command"] != "'/old/rex-amq-adapter' __internal pane-title --agent agy" {
		t.Fatalf("title block: %v", block.vals)
	}
	// /title off, then the binary moves.
	block.set("enabled", false)
	b, _ := marshal(root)
	if err := os.WriteFile(settings, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if items, err := Setup(agents, Options{SelfBin: "/new/rex-amq-adapter"}); err != nil || items[2].Change != "updated" {
		t.Fatalf("update: %+v %v", items, err)
	}
	root, _ = parseObject([]byte(read(t, settings)))
	block = root.vals["title"].(*object)
	if block.vals["enabled"] != false || block.vals["command"] != "'/new/rex-amq-adapter' __internal pane-title --agent agy" {
		t.Fatalf("update must keep enabled and move the command: %v", block.vals)
	}
	if _, err := Remove(agents, Options{SelfBin: "/new/rex-amq-adapter"}); err != nil {
		t.Fatal(err)
	}
	if root, _ = parseObject([]byte(read(t, settings))); strings.Join(root.keys, ",") != "model,statusLine" {
		t.Fatalf("after remove: %v", root.keys)
	}

	const mine = `{"title": {"type": "command", "command": "~/my-title.sh"}}`
	if err := os.WriteFile(settings, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, _ := Status(agents, "/new/rex-amq-adapter"); st[2].State != "foreign" {
		t.Fatalf("someone else's title: %+v", st)
	}
	if items, _ := Setup(agents, Options{SelfBin: "/new/rex-amq-adapter"}); items[2].Change != "conflict" || !strings.Contains(read(t, settings), "my-title.sh") {
		t.Fatalf("setup replaced someone else's title: %+v", items)
	}
	if items, _ := Remove(agents, Options{SelfBin: "/new/rex-amq-adapter"}); items[2].Change != "kept" || !strings.Contains(read(t, settings), "my-title.sh") {
		t.Fatalf("remove dropped someone else's title: %+v", items)
	}
}

// An install from before StopFailure reads as outdated for Claude and gains
// it on the next setup; remove takes a StopFailure entry of ours away from any
// harness, so one left in Codex's file by another version goes too.
func TestStopFailureUpgradeAndRemoval(t *testing.T) {
	dir, agents := setup(t)
	self := "/opt/x/rex-amq-adapter"
	if _, err := Setup(agents, Options{SelfBin: self}); err != nil {
		t.Fatal(err)
	}
	edit := func(path string, f func(hooks map[string]any)) {
		t.Helper()
		var root map[string]any
		if err := json.Unmarshal([]byte(read(t, path)), &root); err != nil {
			t.Fatal(err)
		}
		f(root["hooks"].(map[string]any))
		b, _ := json.MarshalIndent(root, "", "  ")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	claudeFile := filepath.Join(dir, ".claude", "settings.json")
	codexFile := filepath.Join(dir, ".codex", "hooks.json")
	var claude, codex Agent
	for _, a := range agents {
		switch a.Kind {
		case core.Claude:
			claude = a
		case core.Codex:
			codex = a
		}
	}
	edit(claudeFile, func(h map[string]any) { delete(h, "StopFailure") })
	if st, err := hookState(claude, self); err != nil || st != "outdated" {
		t.Fatalf("Claude without StopFailure: %q %v", st, err)
	}
	if _, err := Setup(agents, Options{SelfBin: self}); err != nil {
		t.Fatal(err)
	}
	if st, err := hookState(claude, self); err != nil || st != "current" || !strings.Contains(read(t, claudeFile), `"StopFailure"`) {
		t.Fatalf("setup did not add StopFailure back: %q %v", st, err)
	}
	edit(codexFile, func(h map[string]any) {
		h["StopFailure"] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCommand(self, "stop-failure", core.Codex), "timeout": 3}}}}
	})
	if _, err := Remove([]Agent{codex}, Options{SelfBin: self}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, codexFile), "StopFailure") {
		t.Fatalf("remove left Codex's stray StopFailure:\n%s", read(t, codexFile))
	}
}

// The stub carries the guide's index as this binary generates it; a stub an
// older binary wrote (here, the single-guide stub before topics) reads
// outdated until setup rewrites it, and remove still removes it.
func TestSkillStubCarriesTheGeneratedIndex(t *testing.T) {
	dir, agents := setup(t)
	self := "/opt/rex/rex-amq-adapter"
	s := stub(self)
	if !strings.Contains(s, guide.Index(self)) || !strings.Contains(s, "`"+self+" skill show <topic> --text`") {
		t.Fatalf("stub lacks the generated index:\n%s", s)
	}
	if n := len(guide.Index(self)); n > guide.MaxIndex {
		t.Errorf("index in the stub is %d bytes", n)
	}
	old := "---\nname: rex-amq-adapter\nmetadata:\n  " + stubMarker + ": \"1\"\n---\nRun `" + self + " skill show --text` and follow the guide it prints.\n"
	path := filepath.Join(dir, ".claude", "skills", skillName, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, _ := Status(agents[:1], self); st[0].Kind != "skill" || st[0].State != "outdated" {
		t.Fatalf("an older stub reads %+v", st[0])
	}
	if items, err := Setup(agents[:1], Options{SelfBin: self}); err != nil || items[0].Change != "updated" || read(t, path) != s {
		t.Fatalf("setup over an older stub: %+v %v", items, err)
	}
	if st, _ := Status(agents[:1], self); st[0].State != "current" {
		t.Fatalf("after setup: %+v", st[0])
	}
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if items, err := Remove(agents[:1], Options{SelfBin: self}); err != nil || items[0].Change != "removed" || exists(path) {
		t.Fatalf("remove of an older stub: %+v %v", items, err)
	}
}
