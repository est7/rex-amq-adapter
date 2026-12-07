package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/est7/rex-amq-adapter/internal/app"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// The fence through the real bootstrap: a binary built with its own fence
// root runs `__internal consult-exec` for a bound receipt, which executes a
// shell in place; from that shell, a human-only command is refused (exit 6,
// consult_process) with the environment it inherited, under env -i, and
// under another state directory, while the same command outside it passes.
func TestConsultBootstrapFence(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the adapter")
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fence := filepath.Join(scratch, "fence")
	bin := filepath.Join(scratch, "adapter")
	build := exec.Command("go", "build", "-ldflags", "-X github.com/est7/rex-amq-adapter/internal/app.FenceRoot="+fence, "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	home := isolate(t)
	state := os.Getenv("REX_AMQ_ADAPTER_HOME")
	s := store.Store{P: store.Paths{Home: state}}
	if err := s.PutConsult(store.ConsultReceipt{ID: "rcpt", State: store.ConsultBound, Server: "unix:///x", SessionID: "session:s", Window: "window:w", Block: "block:b", Harness: "claude", OpenedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(home, "probe.sh")
	results := filepath.Join(home, "results")
	script := "#!/bin/sh\n" +
		"run() { label=$1; shift; out=$(\"$@\" trust grant /tmp --dry-run --json 2>&1); echo \"$label exit=$? $out\" >>'" + results + "'; }\n" +
		"run inherited '" + bin + "'\n" +
		"run env-i env -i '" + bin + "'\n" +
		"run other-state env REX_AMQ_ADAPTER_HOME='" + filepath.Join(home, "other") + "' HOME='" + filepath.Join(home, "other") + "' '" + bin + "'\n" +
		"( sh -c 'sleep 0' ; run grandchild '" + bin + "' )\n"
	if err := os.WriteFile(probe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "__internal", "consult-exec", "rcpt", "--", "/bin/sh", probe)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}
	b, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 4 {
		t.Fatalf("results:\n%s", b)
	}
	for _, l := range lines {
		if !strings.Contains(l, "exit=6") || !strings.Contains(l, `"reason":"consult_process"`) {
			t.Errorf("not fenced: %s", l)
		}
	}
	r, ok, err := s.Consult("rcpt")
	if err != nil || !ok || r.Process.PID == 0 || r.Process.StartTime == 0 {
		t.Fatalf("the receipt's process: %+v %v %v", r, ok, err)
	}
	entries, _ := os.ReadDir(filepath.Join(fence, "rex-amq-consult-"+strconv.Itoa(os.Getuid())))
	if len(entries) != 1 {
		t.Fatalf("fence entries %v", entries)
	}
	// Outside the consult the same command passes the consult fence. The
	// human guard may still refuse it when `go test` itself runs under an
	// agent harness; that guard is TestHumanGate's, not this test's.
	out, err := exec.Command(bin, "trust", "grant", "/tmp", "--dry-run", "--json").CombinedOutput()
	var env struct {
		Error *struct {
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(out, &env)
	if env.Error != nil && env.Error.Details.Reason == app.GuardConsult {
		t.Errorf("the user was fenced: %v %s", err, out)
	}
	// A second bootstrap of the same launch is refused: one process only.
	if out, err := exec.Command(bin, "__internal", "consult-exec", "rcpt", "--", "/bin/true").CombinedOutput(); err == nil {
		t.Errorf("a second bootstrap ran: %s", out)
	}
}
