package trust

import (
	"strings"
	"testing"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// Every kind of the inventory (core.Kinds) has a folder-trust rule; a kind
// outside it has none, and its check fails closed.
func TestKindInventoryTrustRules(t *testing.T) {
	home := t.TempDir()
	g := Gate{Stores: StoresFor(home, func(string) string { return "" })}
	dir := t.TempDir()
	for _, k := range core.Kinds() {
		if _, err := g.Check(k, dir); err != nil && strings.Contains(err.Error(), "no folder-trust rule") {
			t.Errorf("%s: %v", k, err)
		}
	}
	v, err := g.Check("bogus", dir)
	if err == nil || v.Trusted {
		t.Errorf("an unknown kind's trust check: %+v %v", v, err)
	}
}
