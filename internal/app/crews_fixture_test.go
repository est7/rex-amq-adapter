package app

import (
	"testing/fstest"

	"github.com/est7/rex-amq-adapter/internal/crew"
)

// testCrews is the built-in library plus two crews with a lead and members
// of their own, for the tests of crew mechanics (claiming a session's crew,
// a taken crew, a crew's lead, the members it still needs), which are
// generic over crews while the only built-in crew is design. They are this
// package's test data, never shipped.
func testCrews() crew.Library {
	fsys := fstest.MapFS{
		"pair/team-conventions.md": {Data: []byte("---\nlead: implementer\nmembers: implementer, reviewer\n---\nThis crew is a two-agent loop: the implementer builds, the reviewer critiques.")},
		"ship/team-conventions.md": {Data: []byte("---\nlead: implementer\nmembers: implementer, reviewer, qa\n---\nThis crew is a three-agent pipeline: the implementer builds, the reviewer critiques, QA runs it.")},
	}
	return append(crew.Library{{Name: "built-in", FS: fsys}}, crew.Builtin()...)
}
