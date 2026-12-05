package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The kind inventory (Kinds) is what ParseKind accepts: each kind parses as
// itself and names its handles, and nothing else parses.
func TestKindInventoryParses(t *testing.T) {
	if len(Kinds()) == 0 {
		t.Fatal("an empty kind inventory")
	}
	for _, k := range Kinds() {
		if got, err := ParseKind(string(k)); err != nil || got != k {
			t.Errorf("ParseKind(%q) = %q, %v", k, got, err)
		}
		if got := KindOf(NameHandle(k, nil)); got != k {
			t.Errorf("KindOf(%s handle) = %q", k, got)
		}
	}
	for _, s := range []string{"", "bogus", "Claude", "shell"} {
		if k, err := ParseKind(s); err == nil {
			t.Errorf("ParseKind(%q) = %q, want refused", s, k)
		}
	}
}

// The launch contracts core owns supply every kind of the inventory: the
// efforts its CLI takes and the model and effort flags it starts with. The
// per-kind facts that are documented as absent stay so: a model family of
// its own (Pi runs whatever its user configured), in-process delivery (Pi
// only), the turn-end notification (Claude Code and Codex only), and a
// conversation title (Claude Code and Pi only). A kind outside the inventory
// takes no effort.
func TestKindInventoryCoreContracts(t *testing.T) {
	noFamily := []Kind{Pi}
	inProcess := []Kind{Pi}
	notifies := []Kind{Claude, Codex}
	titles := []Kind{Claude, Pi}
	for _, k := range Kinds() {
		if _, err := ParseLaunch(k, "m-1", "low"); err != nil {
			t.Errorf("%s: %v", k, err)
		}
		args := Launch{Model: "m-1", Effort: "high"}.Args(k, []string{string(k), "--", "brief"})
		if len(args) < 5 || args[0] != string(k) || !slices.Contains(args, "m-1") {
			t.Errorf("%s: launch flags %q", k, args)
		}
		if f := Family(k, ""); (f == "") != slices.Contains(noFamily, k) {
			t.Errorf("%s: family %q", k, f)
		}
		if k.InProcess() != slices.Contains(inProcess, k) || k.Notifies() != slices.Contains(notifies, k) || k.TakesTitle() != slices.Contains(titles, k) {
			t.Errorf("%s: in-process %v notifies %v title %v", k, k.InProcess(), k.Notifies(), k.TakesTitle())
		}
	}
	if _, err := ParseLaunch("bogus", "", "low"); err == nil {
		t.Error("an unknown kind took an effort")
	}
}

// Kinds lists exactly the Kind constants the package declares, read from its
// source apart from the list, so a declared harness cannot be left out of the
// inventory and every contract test over it.
func TestKindsListsEveryDeclaredKind(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var declared []Kind
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			v, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := v.Type.(*ast.Ident); !ok || id.Name != "Kind" {
				return true
			}
			for _, val := range v.Values {
				if lit, ok := val.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					declared = append(declared, Kind(s))
				}
			}
			return true
		})
	}
	slices.Sort(declared)
	listed := Kinds()
	slices.Sort(listed)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Errorf("declared kinds %q, Kinds() %q", declared, listed)
	}
}
