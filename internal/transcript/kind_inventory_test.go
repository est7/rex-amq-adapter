package transcript

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// transcriptFixture is one kind's transcript as its harness stores it under
// a home directory: path is where, write puts it there, and row and cwd are
// what the reader must find in it ("" for a cwd the transcript does not
// name, documented as unsupported).
type transcriptFixture struct {
	path  string
	write func(t *testing.T, path string)
	row   string
	cwd   string
}

// transcriptFixtures has an entry for every kind of the inventory; one
// missing fails TestKindInventoryTranscripts.
var transcriptFixtures = map[core.Kind]transcriptFixture{
	core.Claude: {
		path: ".claude/projects/-work/sid-1.jsonl",
		write: func(t *testing.T, path string) {
			write(t, path, `{"type":"assistant","uuid":"u1","cwd":"/work","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
`)
		},
		row: "u1", cwd: "/work",
	},
	core.Codex: {
		path: ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-sid-1.jsonl",
		write: func(t *testing.T, path string) {
			write(t, path, `{"timestamp":"2026-11-10T02:00:00.000Z","type":"session_meta","payload":{"id":"sid-1","cwd":"/work"}}
{"timestamp":"2026-11-10T02:00:01.000Z","type":"response_item","payload":{"type":"function_call","call_id":"call_1","name":"exec","arguments":"{}"}}
`)
		},
		row: "call_1", cwd: "/work",
	},
	core.Pi: {
		path: ".pi/agent/sessions/--work--/2026-11-10T02-00-00-000Z_sid-1.jsonl",
		write: func(t *testing.T, path string) {
			write(t, path, `{"type":"session","id":"sid-1"}
{"type":"message","id":"m1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc_1","name":"bash"}]}}
`)
		},
		row: "tc_1",
	},
	core.Agy: {
		path: ".gemini/antigravity-cli/conversations/sid-1.db",
		write: func(t *testing.T, path string) {
			if _, err := exec.LookPath("sqlite3"); err != nil {
				t.Skip("sqlite3 not installed")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			sql := "create table steps (idx integer primary key, step_type integer, status integer, error_details blob); insert into steps values (1, 17, 3, null);"
			if out, err := exec.Command("sqlite3", path, sql).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		},
		row: "1",
	},
}

// Every kind of the inventory (core.Kinds) has a transcript reader: Read,
// by session, and ReadPath, by file, each find the row its harness wrote;
// Cwd finds the working directory where the transcript names one and is
// documented as unsupported (Pi, Antigravity) where it does not. A kind
// outside the inventory has no transcript to read.
func TestKindInventoryTranscripts(t *testing.T) {
	ctx := context.Background()
	for _, k := range core.Kinds() {
		f, ok := transcriptFixtures[k]
		if !ok {
			t.Errorf("%s: no transcript fixture", k)
			continue
		}
		t.Run(string(k), func(t *testing.T) {
			home := t.TempDir()
			dirs := core.HarnessDirs(home, nil)
			path := filepath.Join(home, f.path)
			f.write(t, path)
			has := func(tail core.Tail) bool {
				for _, r := range tail.Rows {
					if r.ID == f.row || r.ToolID == f.row {
						return true
					}
				}
				return false
			}
			if tail, ok, err := Read(ctx, dirs, k, "sid-1", 10); err != nil || !ok || !has(tail) {
				t.Errorf("Read: %v %v %+v", ok, err, tail.Rows)
			}
			if tail, ok, err := ReadPath(ctx, path, k, 10); err != nil || !ok || !has(tail) {
				t.Errorf("ReadPath: %v %v %+v", ok, err, tail.Rows)
			}
			if got := Cwd(ctx, dirs, k, "sid-1"); got != f.cwd {
				t.Errorf("Cwd %q, want %q", got, f.cwd)
			}
		})
	}
	dirs := core.HarnessDirs(t.TempDir(), nil)
	if p := pattern(dirs, "bogus", "sid-1"); p != "" {
		t.Errorf("an unknown kind's transcript pattern %q", p)
	}
	if _, ok, err := Read(ctx, dirs, "bogus", "sid-1", 1); ok || err != nil {
		t.Errorf("an unknown kind's transcript read: %v %v", ok, err)
	}
}
