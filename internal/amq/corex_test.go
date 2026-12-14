package amq

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemLabelAndCorexAmqEnvWithoutLegacyFallback(t *testing.T) {
	if SystemLabel != "corex" {
		t.Fatalf("SystemLabel = %q, want corex", SystemLabel)
	}
	if (Header{Labels: []string{"rex-amq-adapter"}}).System() {
		t.Fatal("legacy rex-amq-adapter label must not match Header.System()")
	}
	if !(Header{Labels: []string{"corex"}}).System() {
		t.Fatal("corex label did not match Header.System()")
	}

	dir := t.TempDir()
	fakeAmq := filepath.Join(dir, "amq")
	if err := os.WriteFile(fakeAmq, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", fakeAmq)
	t.Setenv("REX_AMQ_AMQ", filepath.Join(dir, "nonexistent-legacy"))
	got, err := ResolveBin()
	if err != nil || got != fakeAmq {
		t.Fatalf("ResolveBin with COREX_AMQ = %q %v, want %q", got, err, fakeAmq)
	}

	t.Setenv("COREX_AMQ", "")
	t.Setenv("REX_AMQ_AMQ", fakeAmq)
	t.Setenv("PATH", filepath.Join(dir, "empty-path"))
	t.Setenv("HOME", dir)
	if got, err := ResolveBin(); err == nil && got == fakeAmq {
		t.Fatalf("ResolveBin fell back to legacy REX_AMQ_AMQ: %q", got)
	}
}
