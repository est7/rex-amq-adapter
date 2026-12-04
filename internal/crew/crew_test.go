package crew

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// Every prompt is built in: a project's or the user's crews directory sets
// routing.toml only, and a crew, role, or conventions file in it, shadowing
// a built-in one or not, is never read.
func TestPromptsComeOnlyFromTheBuiltInLayer(t *testing.T) {
	project := fstest.MapFS{
		"design/team-conventions.md": {Data: []byte("project design conventions")},
		"design/architect.md":        {Data: []byte("project design architect")},
		"roles/qa.md":                {Data: []byte("project qa")},
	}
	user := fstest.MapFS{
		"roles/reviewer.md":        {Data: []byte("SHADOW-SENTINEL user reviewer")},
		"solo/team-conventions.md": {Data: []byte("user solo conventions")},
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l := append(Library{{Name: "project", FS: project, Dir: "/p"}, {Name: "user", FS: user, Dir: "/u"}}, Builtin()...)
	for _, tc := range []struct{ crew, role, want string }{
		{"design", "architect", "You are an architect."},
		{"", "reviewer", "You are the reviewer."},
		{"solo", "reviewer", "You are the reviewer."},
		{"design", "implementer", "You are the implementer."},
	} {
		p, ok, err := l.Role(tc.crew, tc.role)
		if err != nil || !ok || !strings.HasPrefix(p.Text, tc.want) || p.Path != "" {
			t.Errorf("Role(%q, %q) = %+v %v %v, want the built-in %q", tc.crew, tc.role, p, ok, err, tc.want)
		}
	}
	if p, ok, _ := l.Conventions("design"); !ok || !strings.HasPrefix(p.Text, "This crew argues") || p.Path != "" {
		t.Errorf("design conventions: %+v", p)
	}
	for _, crew := range []string{"solo", "nosuch"} {
		if _, ok, _ := l.Conventions(crew); ok {
			t.Errorf("crew %s has conventions", crew)
		}
	}
	if _, ok, _ := l.Role("", "qa"); ok {
		t.Error("a project's role prompt was read")
	}
	for _, role := range []string{"", "team-conventions", "nosuch"} {
		if _, ok, _ := l.Role("design", role); ok {
			t.Errorf("%q must not resolve to a role prompt", role)
		}
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Layer != "built-in" || e.Crew == "solo" || slices.Contains(e.Roles, "qa") {
			t.Errorf("listed %+v", e)
		}
	}
}

// The built-in prompts are the five roles and the design crew, each small,
// and none names a harness: a harness's quirks come from the adapter, for
// that harness only (core.HarnessNote).
func TestBuiltinCrewsAreCompleteAndSmall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l := Load("")
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	var crews []string
	got := map[string]Entry{}
	for _, e := range entries {
		got[e.Crew] = e
		if e.Crew != "" {
			crews = append(crews, e.Crew)
		}
	}
	if strings.Join(crews, ",") != "design" || !got["design"].Conventions {
		t.Errorf("crews %v: %+v", crews, got["design"])
	}
	if roles := strings.Join(got[""].Roles, ","); roles != "architect,consultant,implementer,personal,reviewer" {
		t.Errorf("shared roles: %s", roles)
	}
	harness := regexp.MustCompile(`(?i)\b(claude|codex|agy|antigravity|gemini|pi)\b`)
	for _, e := range entries {
		for _, r := range e.Roles {
			p, ok, err := l.Role(e.Crew, r)
			if err != nil || !ok || len(p.Text) > 3000 {
				t.Errorf("role %s/%s: %d bytes, ok %v, %v", e.Crew, r, len(p.Text), ok, err)
			}
			if m := harness.FindString(p.Text); m != "" {
				t.Errorf("role %s/%s names harness %q", e.Crew, r, m)
			}
		}
		if e.Conventions {
			p, _, _ := l.Conventions(e.Crew)
			if len(p.Text) > 3000 {
				t.Errorf("conventions of %s: %d bytes", e.Crew, len(p.Text))
			}
			if m := harness.FindString(p.Text); m != "" {
				t.Errorf("conventions of %s name harness %q", e.Crew, m)
			}
		}
	}
}

// A project's routing.toml is found from any directory below it, while
// its prompt files are not read.
func TestProjectCrewsAreFoundAboveTheAgentsDirectory(t *testing.T) {
	root := t.TempDir()
	crews := filepath.Join(root, ".agents", "crews")
	deep := filepath.Join(root, "app", "src")
	for _, d := range []string{filepath.Join(crews, "roles"), deep} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(crews, "roles", "reviewer.md"), []byte("project reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crews, RoutingFile), []byte("[role.reviewer]\nharness = [\"pi\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if r, err := Load(deep).Routing("reviewer"); err != nil || r.Layer != "project" {
		t.Fatalf("project routing from a subdirectory: %+v %v", r, err)
	}
	if p, ok, err := Load(deep).Role("", "reviewer"); err != nil || !ok || p.Text == "project reviewer" {
		t.Fatalf("a project role prompt was read: %+v %v %v", p, ok, err)
	}
}

func TestNameFoldsTabLabels(t *testing.T) {
	for in, want := range map[string]string{"Pair": "pair", "ship it!": "ship-it", "../etc": "etc", "Window 82b616eb": "window-82b616eb", "": ""} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

// A crew's header declares who leads and who it is made of; the briefing an
// agent reads never shows it.
func TestCrewHeaderDeclaresItsShape(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l := Load("")
	for name, want := range map[string]struct {
		lead    string
		members []string
	}{
		"design": {"architect", []string{"architect", "architect"}},
	} {
		c, ok, err := l.Crew(name)
		if err != nil || !ok || c.Lead != want.lead || !slices.Equal(c.Members, want.members) {
			t.Errorf("%s: %+v %v %v, want %v", name, c, ok, err, want)
		}
		if strings.Contains(c.Conventions.Text, "lead:") || strings.HasPrefix(c.Conventions.Text, "---") || !strings.HasPrefix(c.Conventions.Text, "This crew") {
			t.Errorf("%s: the header reached the conventions: %q", name, c.Conventions.Text[:40])
		}
		if p, _, _ := l.Conventions(name); p.Text != c.Conventions.Text {
			t.Errorf("%s: Conventions and Crew disagree", name)
		}
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Crew == "design" && (e.Lead != "architect" || !slices.Equal(e.Members, []string{"architect", "architect"})) {
			t.Errorf("listed design: %+v", e)
		}
	}
}

func TestCrewHeaders(t *testing.T) {
	for text, want := range map[string]struct {
		lead, body string
		members    []string
		bad        bool
	}{
		"no header": {body: "no header"},
		"---\nlead: Lead\nmembers: a, B ,\n---\nbody": {lead: "lead", members: []string{"a", "b"}, body: "body"},
		"---\n\nlead: x\n---\n":                       {lead: "x"},
		"---\nlead: x\nbody":                          {bad: true},
		"---\nleader: x\n---\nbody":                   {bad: true},
		"---\njust words\n---\nbody":                  {bad: true},
	} {
		lead, members, body, err := parseHeader(text)
		if (err != nil) != want.bad {
			t.Errorf("%q: err %v", text, err)
			continue
		}
		if !want.bad && (lead != want.lead || !slices.Equal(members, want.members) || body != want.body) {
			t.Errorf("%q: %q %v %q", text, lead, members, body)
		}
	}
	bad := Library{{Name: "built-in", FS: fstest.MapFS{"x/team-conventions.md": {Data: []byte("---\nleader: y\n---\n")}}}}
	if _, _, err := bad.Crew("x"); err == nil || !strings.Contains(err.Error(), "x/team-conventions.md") {
		t.Errorf("a broken header is not reported with its file: %v", err)
	}
}

// A crew name is read whole, a hyphenated one included, and other
// characters fold to "-".
func TestCrewName(t *testing.T) {
	if Name("ship-topic") != "ship-topic" || Name("Pair") != "pair" {
		t.Errorf("Name: %q, %q", Name("ship-topic"), Name("Pair"))
	}
	if Name("ship | login") != "ship-login" {
		t.Errorf("Name changed: %q", Name("ship | login"))
	}
}

func TestPurposeSaysMoreThanWhoItIs(t *testing.T) {
	for text, want := range map[string]string{
		"You are QA. You run the candidate the way a user would. Then report.": "You are QA. You run the candidate the way a user would.",
		"This tab is a two-agent loop: the implementer builds. More.\n\n1. x":  "This tab is a two-agent loop: the implementer builds.",
		"One line\nwrapped here.\n\nSecond paragraph.":                         "One line wrapped here.",
		"": "",
	} {
		if got := Purpose(text); got != want {
			t.Errorf("Purpose(%q) = %q, want %q", text, got, want)
		}
	}
}
