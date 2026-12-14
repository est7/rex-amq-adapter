package hub

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigPathUsesCorexAndIgnoresLegacyConfigDir(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	legacyHub := filepath.Join(home, "legacy-hub")
	if err := os.MkdirAll(legacyHub, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyCfg := filepath.Join(xdg, "rex-amq-adapter", "config.toml")
	if err := os.MkdirAll(filepath.Dir(legacyCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyCfg, []byte("hub_dirs = [\""+legacyHub+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": xdg,
	}
	getenv := func(k string) string { return env[k] }

	gotPath, err := ConfigPath(getenv)
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	wantPath := filepath.Join(xdg, "corex", "config.toml")
	if gotPath != wantPath {
		t.Fatalf("ConfigPath = %q, want %q", gotPath, wantPath)
	}
	// Clean-slate: legacy rex-amq-adapter/config.toml must NOT be read.
	dirs, err := Dirs(getenv)
	if err != nil {
		t.Fatalf("Dirs: %v", err)
	}
	if len(dirs) != 0 {
		t.Fatalf("Dirs read legacy config: got %+v, want empty", dirs)
	}

	// Default without XDG_CONFIG_HOME resolves to ~/.config/corex/config.toml.
	delete(env, "XDG_CONFIG_HOME")
	gotDefault, err := ConfigPath(getenv)
	if err != nil {
		t.Fatalf("ConfigPath default: %v", err)
	}
	if wantDefault := filepath.Join(home, ".config", "corex", "config.toml"); gotDefault != wantDefault {
		t.Fatalf("ConfigPath default = %q, want %q", gotDefault, wantDefault)
	}
}
