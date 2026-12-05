package install

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// piDriver loads the extension into a stand-in for Pi's extension API and
// plays a session through it: its start is refused admission (the adapter
// replies no inbox), mail waits, its first prompt is admitted (the reply
// names the inbox), its run ends, and new mail arrives while it is idle.
// Each pi.sendMessage prints as a line "SEND <json>"; marks print as "MARK
// <name>".
const piDriver = `
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const inbox = process.argv[3];
import * as fs from "node:fs";
const handlers = {};
const pi = {
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: (message, opts) => console.log("SEND " + JSON.stringify({ content: message.content, opts: opts || {} })),
	setSessionName: () => {},
};
extension(pi);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
console.log("MARK refused");
await handlers.session_start({}, { sessionManager: { getSessionId: () => "s1" } });
fs.writeFileSync(inbox + "/early.md", "x");
await sleep(800);
console.log("MARK prompt");
await handlers.before_agent_start({});
handlers.agent_start();
await sleep(800);
handlers.agent_settled();
console.log("MARK idle");
fs.writeFileSync(inbox + "/late.md", "x");
await sleep(2500);
console.log("MARK done");
process.exit(0);
`

// piStub is a stand-in adapter binary: session-start refuses (no inbox), a
// prompt admits (the inbox), and mail announces what waits in the inbox,
// moving it aside as the adapter's ledger would.
const piStub = `#!/bin/sh
cat >/dev/null
case "$2" in
session-start) echo '{"notice":"refused"}' ;;
user-prompt-submit) printf '{"inbox":"%s"}\n' "$INBOX" ;;
mail)
	set -- "$INBOX"/*.md
	if [ -e "$1" ]; then
		names=$(cd "$INBOX" && ls *.md | tr '\n' ' ')
		mkdir -p "$INBOX/../seen" && mv "$INBOX"/*.md "$INBOX/../seen/"
		printf '{"notice":"mail %s"}\n' "$names"
	else
		echo '{}'
	fi ;;
*) echo '{}' ;;
esac
`

// A Pi session refused admission at its start, and admitted at a later
// prompt, watches its inbox from that prompt's reply: mail that waited is
// delivered then, and mail that arrives while it is idle starts a turn of its
// own. Before, only session_start armed the watch, so such a Pi never heard
// idle mail.
func TestPiExtensionArmsInboxWhenAdmittedAtAPrompt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "adapter")
	if err := os.WriteFile(stub, []byte(piStub), 0o700); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(ext, []byte(piExtension(stub)), 0o600); err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driver, []byte(piDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, driver, ext, inbox)
	cmd.Env = append(os.Environ(), "INBOX="+inbox)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	phase := ""
	sent := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "MARK "):
			phase = strings.TrimPrefix(line, "MARK ")
		case strings.HasPrefix(line, "SEND "):
			sent[phase] = append(sent[phase], strings.TrimPrefix(line, "SEND "))
		}
	}
	// Refused at its start: the notice, and no delivery of the waiting mail.
	if got := sent["refused"]; len(got) != 1 || !strings.Contains(got[0], `"refused"`) {
		t.Errorf("after the refused start: %q\n%s", got, out)
	}
	// Admitted at the prompt: the mail that waited is delivered.
	if got := strings.Join(sent["prompt"], "\n"); !strings.Contains(got, "early.md") {
		t.Errorf("the admitting prompt delivered no waiting mail: %q\n%s", got, out)
	}
	// Idle: new mail starts a turn of its own.
	got := strings.Join(sent["idle"], "\n")
	if !strings.Contains(got, "late.md") || !strings.Contains(got, `"triggerTurn":true`) {
		t.Errorf("idle mail did not wake the admitted Pi: %q\n%s", got, out)
	}
}
