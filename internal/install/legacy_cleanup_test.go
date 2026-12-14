package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
)

const legacyStubTemplate = `---
name: rex-amq-adapter
description: "legacy"
metadata:
  rex-amq-adapter-stub: "1"
---
<!-- Installed by "rex-amq-adapter install setup". -->
`

const legacyPiExtTemplate = `// rex-amq-adapter-extension: 1
// Installed by "rex-amq-adapter setup".
const BIN = "/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter";
export default function () {}
`

func setupAllHarnesses(t *testing.T) (string, []Agent) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dir, ".pi", "agent"))
	for _, rel := range []string{
		".claude",
		".codex",
		filepath.Join(".gemini", "config"),
		filepath.Join(".gemini", "antigravity-cli"),
		filepath.Join(".pi", "agent", "extensions"),
	} {
		if err := os.MkdirAll(filepath.Join(dir, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	agents, err := Agents([]core.Kind{core.Claude, core.Codex, core.Agy, core.Pi})
	if err != nil {
		t.Fatal(err)
	}
	return dir, agents
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyArtifactsReportedByStatusAndCleanedBySetupAcrossAllHarnesses(t *testing.T) {
	dir, agents := setupAllHarnesses(t)
	oldBin := "/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter"
	newBin := "/opt/homebrew/opt/corex/bin/corex"

	// Seed legacy skill stubs in Claude, shared ~/.agents (Codex + Pi), and Antigravity.
	claudeLegacySkill := filepath.Join(dir, ".claude", "skills", "rex-amq-adapter")
	sharedLegacySkill := filepath.Join(dir, ".agents", "skills", "rex-amq-adapter")
	agyLegacySkill := filepath.Join(dir, ".gemini", "config", "skills", "rex-amq-adapter")
	for _, d := range []string{claudeLegacySkill, sharedLegacySkill, agyLegacySkill} {
		writeTestFile(t, filepath.Join(d, "SKILL.md"), legacyStubTemplate)
	}

	// Seed legacy Claude settings.json with user hook + legacy rex-amq-adapter hooks.
	claudeSettings := filepath.Join(dir, ".claude", "settings.json")
	writeTestFile(t, claudeSettings, `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "rtk hook"}]}],
    "SessionStart": [{"hooks": [{"type": "command", "command": "'`+oldBin+`' hook session-start --agent claude 2>/dev/null || true", "timeout": 5}]}],
    "Stop": [
      {"hooks": [{"type": "command", "command": "echo user-stop"}]},
      {"hooks": [{"type": "command", "command": "'`+oldBin+`' hook stop --agent claude 2>/dev/null || true", "timeout": 3}]}
    ],
    "StopFailure": [{"hooks": [{"type": "command", "command": "'`+oldBin+`' hook stop-failure --agent claude 2>/dev/null || true", "timeout": 3}]}]
  }
}
`)

	// Seed legacy Codex hooks.json with a user hook BEFORE and AFTER our legacy
	// Stop hook (to verify in-place position preservation), plus a stray legacy StopFailure.
	codexHooks := filepath.Join(dir, ".codex", "hooks.json")
	writeTestFile(t, codexHooks, `{
  "hooks": {
    "Stop": [
      {"hooks": [{"type": "command", "command": "echo before-stop", "timeout": 10}]},
      {"hooks": [{"type": "command", "command": "'`+oldBin+`' hook stop --agent codex 2>/dev/null || true", "timeout": 3}]},
      {"hooks": [{"type": "command", "command": "echo after-stop", "timeout": 10}]}
    ],
    "StopFailure": [
      {"hooks": [{"type": "command", "command": "'`+oldBin+`' hook stop-failure --agent codex 2>/dev/null || true", "timeout": 3}]}
    ]
  }
}
`)

	// Seed legacy Antigravity hooks.json and settings.json (with enabled: false preserved).
	agyHooksFile := filepath.Join(dir, ".gemini", "config", "hooks.json")
	writeTestFile(t, agyHooksFile, `{
  "orca-status": {
    "Stop": [{"type": "command", "command": "echo orca-stop", "timeout": 10}]
  },
  "rex-amq-adapter": {
    "SessionStart": [{"type": "command", "command": "'`+oldBin+`' hook session-start --agent agy 2>/dev/null || true", "timeout": 5}],
    "PreInvocation": [{"type": "command", "command": "'`+oldBin+`' hook pre-invocation --agent agy 2>/dev/null || true", "timeout": 3}],
    "Stop": [{"type": "command", "command": "'`+oldBin+`' hook stop --agent agy 2>/dev/null || true", "timeout": 3}]
  }
}
`)
	agySettings := filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json")
	writeTestFile(t, agySettings, `{
  "model": "argon",
  "title": {
    "enabled": false,
    "type": "command",
    "command": "'`+oldBin+`' __internal pane-title --agent agy"
  }
}
`)

	// Seed legacy Pi extension.
	piLegacyExt := filepath.Join(dir, ".pi", "agent", "extensions", "rex-amq-adapter.js")
	writeTestFile(t, piLegacyExt, legacyPiExtTemplate)

	// 1. Status must report every legacy artifact (and dedupe ~/.agents/skills/rex-amq-adapter once).
	st, err := Status(agents, newBin)
	if err != nil {
		t.Fatalf("Status before setup: %v", err)
	}
	legacyByPath := map[string]int{}
	for _, it := range st {
		if it.State == "legacy" {
			legacyByPath[it.Path]++
		}
	}
	for _, wantPath := range []string{
		claudeLegacySkill,
		sharedLegacySkill,
		agyLegacySkill,
		claudeSettings,
		codexHooks,
		agyHooksFile,
		agySettings,
		piLegacyExt,
	} {
		if legacyByPath[wantPath] != 1 {
			t.Errorf("Status legacy count for %s = %d, want 1 (all items: %+v)", wantPath, legacyByPath[wantPath], st)
		}
	}

	// 2. Dry-run setup must report changes/removals while leaving every file untouched.
	claudeBefore := read(t, claudeSettings)
	codexBefore := read(t, codexHooks)
	agyHooksBefore := read(t, agyHooksFile)
	agySettingsBefore := read(t, agySettings)
	dryItems, err := Setup(agents, Options{SelfBin: newBin, DryRun: true})
	if err != nil {
		t.Fatalf("Setup --dry-run: %v", err)
	}
	if !exists(filepath.Join(claudeLegacySkill, "SKILL.md")) || !exists(filepath.Join(sharedLegacySkill, "SKILL.md")) || !exists(filepath.Join(agyLegacySkill, "SKILL.md")) || !exists(piLegacyExt) {
		t.Fatal("dry-run deleted legacy files")
	}
	if read(t, claudeSettings) != claudeBefore || read(t, codexHooks) != codexBefore || read(t, agyHooksFile) != agyHooksBefore || read(t, agySettings) != agySettingsBefore {
		t.Fatal("dry-run modified settings/hooks files")
	}
	dryLegacyRemoved := 0
	for _, it := range dryItems {
		if it.State == "legacy" && it.Change == "removed" {
			dryLegacyRemoved++
		}
	}
	if dryLegacyRemoved != 4 { // 3 legacy skills + 1 legacy Pi ext
		t.Fatalf("dry-run legacy removed items = %d, want 4 (%+v)", dryLegacyRemoved, dryItems)
	}

	// 3. Real setup removes all legacy artifacts and installs corex cleanly.
	items, err := Setup(agents, Options{SelfBin: newBin})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	for _, gone := range []string{claudeLegacySkill, sharedLegacySkill, agyLegacySkill, piLegacyExt} {
		if exists(gone) {
			t.Errorf("legacy artifact still exists after setup: %s", gone)
		}
	}
	for _, path := range []string{claudeSettings, codexHooks, agyHooksFile, agySettings} {
		body := read(t, path)
		if strings.Contains(body, "rex-amq-adapter") {
			t.Errorf("%s still contains rex-amq-adapter after setup:\n%s", path, body)
		}
		if !strings.Contains(body, newBin) {
			t.Errorf("%s missing %s after setup:\n%s", path, newBin, body)
		}
	}

	// Verify Codex hook positions were preserved and stray StopFailure removed.
	codexRoot, err := parseObject([]byte(read(t, codexHooks)))
	if err != nil {
		t.Fatal(err)
	}
	codexEvents := codexRoot.vals["hooks"].(*object)
	if _, hasSF := codexEvents.vals["StopFailure"]; hasSF {
		t.Fatalf("Codex stray legacy StopFailure survived setup:\n%s", read(t, codexHooks))
	}
	stopGroups := codexEvents.vals["Stop"].([]any)
	if len(stopGroups) != 3 {
		t.Fatalf("Codex Stop groups = %d, want 3:\n%s", len(stopGroups), read(t, codexHooks))
	}
	gotCmd := func(idx int) any {
		return stopGroups[idx].(*object).vals["hooks"].([]any)[0].(*object).vals["command"]
	}
	if gotCmd(0) != "echo before-stop" || gotCmd(1) != hookCommand(newBin, "stop", core.Codex) || gotCmd(2) != "echo after-stop" {
		t.Fatalf("Codex Stop positions shifted: [0]=%v [1]=%v [2]=%v", gotCmd(0), gotCmd(1), gotCmd(2))
	}

	// Verify Claude user hooks survived.
	if !strings.Contains(read(t, claudeSettings), "rtk hook") || !strings.Contains(read(t, claudeSettings), "echo user-stop") {
		t.Fatalf("Claude user hooks lost:\n%s", read(t, claudeSettings))
	}

	// Verify Antigravity orca-status survived and title kept enabled: false.
	agyRoot, err := parseObject([]byte(read(t, agyHooksFile)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(agyRoot.keys, ",") != "orca-status,corex" {
		t.Fatalf("Agy hook groups = %v, want [orca-status corex]", agyRoot.keys)
	}
	agySettingsRoot, err := parseObject([]byte(read(t, agySettings)))
	if err != nil {
		t.Fatal(err)
	}
	titleObj := agySettingsRoot.vals["title"].(*object)
	if titleObj.vals["enabled"] != false || titleObj.vals["command"] != titleCommand(newBin) {
		t.Fatalf("Agy title after upgrade = %+v", titleObj.vals)
	}

	// Verify Pi corex.js exists.
	piNewExt := filepath.Join(dir, ".pi", "agent", "extensions", "corex.js")
	if !strings.Contains(read(t, piNewExt), extensionMarker) || !strings.Contains(read(t, piNewExt), newBin) {
		t.Fatalf("Pi corex.js malformed:\n%s", read(t, piNewExt))
	}

	// 4. Status after setup reports every item current and zero legacy items.
	stAfter, err := Status(agents, newBin)
	if err != nil {
		t.Fatalf("Status after setup: %v", err)
	}
	for _, it := range stAfter {
		if it.State != "current" {
			t.Errorf("post-setup Status %s %s (%s) = %q (note=%q), want current", it.Agent, it.Kind, it.Path, it.State, it.Note)
		}
	}

	// 5. Second setup is a complete no-op.
	items2, err := Setup(agents, Options{SelfBin: newBin})
	if err != nil {
		t.Fatalf("second Setup: %v", err)
	}
	for _, it := range items2 {
		if it.Change != "unchanged" {
			t.Errorf("second Setup %s %s = %q, want unchanged (first setup: %+v)", it.Agent, it.Kind, it.Change, items)
		}
	}
}

func TestDualHooksAlongsideCorexAreFlaggedAndRemovedBySetup(t *testing.T) {
	dir, agents := setupAllHarnesses(t)
	oldBin := "/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter"
	newBin := "/opt/homebrew/opt/corex/bin/corex"

	// Install clean corex first.
	if _, err := Setup(agents, Options{SelfBin: newBin}); err != nil {
		t.Fatal(err)
	}

	// Inject leftover legacy hooks alongside current corex hooks in Claude, Codex, and Antigravity.
	claudeFile := filepath.Join(dir, ".claude", "settings.json")
	codexFile := filepath.Join(dir, ".codex", "hooks.json")
	agyFile := filepath.Join(dir, ".gemini", "config", "hooks.json")

	addLegacyHook := func(path, evName, evCmd string, kind core.Kind) {
		t.Helper()
		hf, err := loadHooks(path)
		if err != nil {
			t.Fatal(err)
		}
		events := hf.events()
		v, _ := events.get(evName)
		groups, _ := v.([]any)
		g := newObject()
		g.set("hooks", []any{newEntry(oldBin, evCmd, kind, 3)})
		events.set(evName, append(groups, g))
		if err := hf.save(); err != nil {
			t.Fatal(err)
		}
	}
	addLegacyHook(claudeFile, "Stop", "stop", core.Claude)
	addLegacyHook(codexFile, "Stop", "stop", core.Codex)
	addLegacyHook(codexFile, "StopFailure", "stop-failure", core.Codex)

	hfAgy, err := loadHooks(agyFile)
	if err != nil {
		t.Fatal(err)
	}
	hfAgy.root.set("rex-amq-adapter", agyGroup(oldBin))
	if err := hfAgy.save(); err != nil {
		t.Fatal(err)
	}

	// Status must NOT report current while dual legacy hooks exist.
	st, err := Status(agents, newBin)
	if err != nil {
		t.Fatal(err)
	}
	seenOutdated := map[string]bool{}
	for _, it := range st {
		if it.Kind == "hook" && (it.Path == claudeFile || it.Path == codexFile || it.Path == agyFile) {
			if it.State != "outdated" || !strings.Contains(it.Note, "legacy") {
				t.Errorf("dual-hook status for %s: state=%q note=%q, want outdated with legacy note", it.Path, it.State, it.Note)
			}
			seenOutdated[it.Path] = true
		}
	}
	if len(seenOutdated) != 3 {
		t.Fatalf("expected 3 dual-hook outdated items, got %v", seenOutdated)
	}

	// Setup cleans every legacy hook while keeping exactly one corex hook per event.
	if _, err := Setup(agents, Options{SelfBin: newBin}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{claudeFile, codexFile, agyFile} {
		body := read(t, path)
		if strings.Contains(body, "rex-amq-adapter") {
			t.Errorf("%s still holds legacy hook after setup:\n%s", path, body)
		}
	}
	stAfter, err := Status(agents, newBin)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range stAfter {
		if it.State != "current" {
			t.Errorf("post-cleanup status %s %s = %q (%s)", it.Agent, it.Kind, it.State, it.Note)
		}
	}
}

func TestLegacyCleanupNeverTouchesForeignFilesNonEmptyDirsOrSymlinks(t *testing.T) {
	dir, agents := setupAllHarnesses(t)
	newBin := "/opt/homebrew/opt/corex/bin/corex"

	// 1. Foreign non-stub SKILL.md under ~/.claude/skills/rex-amq-adapter that
	//    even mentions rex-amq-adapter-stub in body prose: must stay untouched even with Force: true.
	foreignSkillFile := filepath.Join(dir, ".claude", "skills", "rex-amq-adapter", "SKILL.md")
	const foreignSkillBody = "---\nname: rex-amq-adapter\n---\nuser custom skill mentioning rex-amq-adapter-stub in prose\n"
	writeTestFile(t, foreignSkillFile, foreignSkillBody)

	// 2. Legacy stub SKILL.md in ~/.agents/skills/rex-amq-adapter alongside a user file keep.txt:
	//    SKILL.md is removed, keep.txt and directory survive.
	nonEmptyDir := filepath.Join(dir, ".agents", "skills", "rex-amq-adapter")
	writeTestFile(t, filepath.Join(nonEmptyDir, "SKILL.md"), legacyStubTemplate)
	keepFile := filepath.Join(nonEmptyDir, "keep.txt")
	writeTestFile(t, keepFile, "do not delete\n")

	// 3. Symlinked Antigravity legacy skill dir: must not be traversed or deleted.
	symTarget := filepath.Join(dir, "real-skill-target")
	writeTestFile(t, filepath.Join(symTarget, "SKILL.md"), legacyStubTemplate)
	agyLegacyDir := filepath.Join(dir, ".gemini", "config", "skills", "rex-amq-adapter")
	if err := os.MkdirAll(filepath.Dir(agyLegacyDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symTarget, agyLegacyDir); err != nil {
		t.Fatal(err)
	}

	// 4. Foreign Pi extension named rex-amq-adapter.js mentioning the marker
	//    only outside line 1: must stay untouched.
	foreignPiExt := filepath.Join(dir, ".pi", "agent", "extensions", "rex-amq-adapter.js")
	const foreignPiBody = "// user custom extension\n// note: not rex-amq-adapter-extension: 1\nexport default function () {}\n"
	writeTestFile(t, foreignPiExt, foreignPiBody)

	// 5. Foreign Antigravity group named "rex-amq-adapter" (without legacy command): must stay untouched.
	agyHooksFile := filepath.Join(dir, ".gemini", "config", "hooks.json")
	writeTestFile(t, agyHooksFile, `{
  "rex-amq-adapter": {
    "Stop": [{"type": "command", "command": "echo user-custom-hook", "timeout": 10}]
  }
}
`)

	// Status should report ONLY the real legacy stub in nonEmptyDir, none of the foreign/symlinked ones.
	st, err := Status(agents, newBin)
	if err != nil {
		t.Fatal(err)
	}
	var legacyPaths []string
	for _, it := range st {
		if it.State == "legacy" {
			legacyPaths = append(legacyPaths, it.Path)
		}
	}
	if len(legacyPaths) != 1 || legacyPaths[0] != nonEmptyDir {
		t.Fatalf("Status legacy paths = %v, want only [%s]", legacyPaths, nonEmptyDir)
	}

	// Setup (even with Force: true) must preserve every foreign/symlinked file and nonEmptyDir/keep.txt.
	if _, err := Setup(agents, Options{SelfBin: newBin, Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, foreignSkillFile); got != foreignSkillBody {
		t.Fatalf("foreign skill file modified: %q", got)
	}
	if exists(filepath.Join(nonEmptyDir, "SKILL.md")) {
		t.Fatal("legacy SKILL.md in non-empty dir was not removed")
	}
	if got := read(t, keepFile); got != "do not delete\n" {
		t.Fatalf("user file beside legacy SKILL.md was modified/deleted: %q", got)
	}
	if !exists(filepath.Join(symTarget, "SKILL.md")) {
		t.Fatal("symlinked legacy skill dir target was deleted")
	}
	if got := read(t, foreignPiExt); got != foreignPiBody {
		t.Fatalf("foreign Pi extension modified: %q", got)
	}
	if !strings.Contains(read(t, agyHooksFile), "echo user-custom-hook") {
		t.Fatalf("foreign Antigravity group modified:\n%s", read(t, agyHooksFile))
	}
}

func TestRemoveLeavesOnlyLegacyArtifactsAlone(t *testing.T) {
	dir, agents := setupAllHarnesses(t)
	oldBin := "/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter"
	newBin := "/opt/homebrew/opt/corex/bin/corex"

	claudeSettings := filepath.Join(dir, ".claude", "settings.json")
	writeTestFile(t, claudeSettings, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"'`+oldBin+`' hook stop --agent claude 2>/dev/null || true","timeout":3}]}]}}`+"\n")
	agySettings := filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json")
	writeTestFile(t, agySettings, `{"title":{"type":"command","command":"'`+oldBin+`' __internal pane-title --agent agy"}}`+"\n")
	piLegacyExt := filepath.Join(dir, ".pi", "agent", "extensions", "rex-amq-adapter.js")
	writeTestFile(t, piLegacyExt, legacyPiExtTemplate)

	items, err := Remove(agents, Options{SelfBin: newBin})
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	for _, it := range items {
		if it.Change == "removed" {
			t.Errorf("Remove deleted legacy artifact it did not install: %+v", it)
		}
	}
	if !strings.Contains(read(t, claudeSettings), oldBin) || !strings.Contains(read(t, agySettings), oldBin) || !exists(piLegacyExt) {
		t.Fatal("Remove altered legacy artifacts")
	}
}
