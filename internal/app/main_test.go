package app

import (
	"os"
	"testing"
)

// The tests run amq themselves too; the identity of an agent running them
// (eval "$(rex-amq-adapter env)") must not stand for theirs. Run as the
// git-slot stub (gitslot_stub_test.go), the binary is that stub instead.
func TestMain(m *testing.M) {
	if dir := os.Getenv(gitSlotStubEnv); dir != "" {
		os.Exit(runGitSlotStub(dir, os.Args[1:]))
	}
	os.Unsetenv("AM_ROOT")
	os.Unsetenv("AM_ME")
	os.Exit(m.Run())
}
