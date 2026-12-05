package crew_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/crew"
)

// A routing table routes to every kind of the inventory (core.Kinds) and
// takes each one's own launch table; a kind outside it is refused.
func TestKindInventoryRouting(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := t.TempDir()
	var b strings.Builder
	var names []string
	for _, k := range core.Kinds() {
		names = append(names, fmt.Sprintf("%q", k))
	}
	fmt.Fprintf(&b, "[role.translator]\nharness = [%s]\n", strings.Join(names, ", "))
	for _, k := range core.Kinds() {
		fmt.Fprintf(&b, "%s = { model = \"m-%s\" }\n", k, k)
	}
	writeRouting(t, filepath.Join(repo, ".agents", "crews"), b.String())
	r, err := crew.Load(repo).Routing("translator")
	if err != nil || !slices.Equal(r.Harnesses, core.Kinds()) {
		t.Fatalf("routing: %+v %v", r, err)
	}
	for _, k := range core.Kinds() {
		if got := r.Launch(k).Model; got != "m-"+string(k) {
			t.Errorf("%s: launch table not read (model %q)", k, got)
		}
	}
	writeRouting(t, filepath.Join(repo, ".agents", "crews"), "[role.translator]\nharness = [\"bogus\"]\n")
	if r, err := crew.Load(repo).Routing("translator"); err == nil {
		t.Errorf("an unknown kind routed: %+v", r)
	}
}
