package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

const (
	repoModulePath = "github.com/est7/rex-amq-adapter"
	repoFsutilPath = repoModulePath + "/internal/fsutil"
)

// knownFlockSites maps every production function or method that calls
// fsutil.Flock, fsutil.FlockShared, or fsutil.FlockDir directly to its
// logical lock domain. Any new production flock call site fails the test
// until it is classified here and verified acyclic.
var knownFlockSites = map[string]string{
	"(" + repoModulePath + "/internal/store.Store).LockWatch":         "watch",
	"(" + repoModulePath + "/internal/store.Store).LockLifecycle":     "lifecycle",
	"(" + repoModulePath + "/internal/store.Store).LockHandle":        "handle",
	"(" + repoModulePath + "/internal/store.Store).LockPane":          "pane",
	"(" + repoModulePath + "/internal/store.Store).LockRedelivery":    "redelivery",
	"(" + repoModulePath + "/internal/store.Store).LockEpicOpening":   "epic_opening",
	"(" + repoModulePath + "/internal/store.Store).AwaitEpicOpenings": "epic_opening",
	"(" + repoModulePath + "/internal/store.Store).LockLedger":        "ledger",
	"(" + repoModulePath + "/internal/store.Store).LockInject":        "inject",
	"(" + repoModulePath + "/internal/store.Store).LockHealth":        "health",
	"(" + repoModulePath + "/internal/store.Store).LockEpicLifecycle": "epic_lifecycle",
	"(" + repoModulePath + "/internal/store.Store).LockConsume":       "consume",
	"(" + repoModulePath + "/internal/store.Store).UpdateTurn":        "turn",
	"(" + repoModulePath + "/internal/store.Store).LockNotify":        "notify",
	"(" + repoModulePath + "/internal/store.Store).LockView":          "view",
	"(" + repoModulePath + "/internal/store.Store).AppendHubInbox":    "hub_inbox",
	"(" + repoModulePath + "/internal/store.Store).LockHubInboxOp":    "hub_inbox_op",
	"(" + repoModulePath + "/internal/app.Env).sweepIfDue":            "roster_sweep",
	repoModulePath + "/internal/amq.lockRegistry":                     "amq_registry",
	"(" + repoModulePath + "/internal/trust.Gate).change":             "trust",
}

// TestFlockLockOrderAcyclic statically parses and type-checks every non-test
// Go package in the repository using only the Go standard library, discovers
// every fsutil.Flock / FlockShared / FlockDir acquisition and wrapper, extracts
// all nested L_outer -> L_inner lock-acquisition edges across the interprocedural
// call graph (including interface dispatch, closures, callbacks, and deferred
// unlock scopes), and proves the resulting lock-order graph is a strict DAG.
func TestFlockLockOrderAcyclic(t *testing.T) {
	t.Run("Repository", func(t *testing.T) {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := loadRepoProgram(repoRoot, repoModulePath)
		if err != nil {
			t.Fatal(err)
		}
		if rawViolations, err := scanAllDiskGoFilesForBypassFlocks(repoRoot, prog.loadedFiles()); err != nil {
			t.Fatal(err)
		} else if len(rawViolations) > 0 {
			t.Fatalf("raw or build-tagged bypass flock call(s) found:\n%s", strings.Join(rawViolations, "\n"))
		}
		res, err := analyzeLockOrder(prog, repoFsutilPath, knownFlockSites)
		if err != nil {
			t.Fatal(err)
		}

		if len(res.RawFlockViolations) > 0 {
			t.Errorf("direct syscall/unix Flock calls outside internal/fsutil:\n%s", strings.Join(res.RawFlockViolations, "\n"))
		}
		if len(res.UnclassifiedSites) > 0 {
			t.Errorf("unclassified fsutil.Flock* call site(s) — add to knownFlockSites and verify lock order:\n%s", strings.Join(res.UnclassifiedSites, "\n"))
		}
		if len(res.MissingKnownSites) > 0 {
			t.Errorf("stale knownFlockSites entries with no matching fsutil.Flock* call:\n%s", strings.Join(res.MissingKnownSites, "\n"))
		}
		if len(res.DuplicateKnownSites) > 0 {
			t.Errorf("known flock wrapper acquired fsutil.Flock* more than once — classify each lock site distinctly:\n%s", strings.Join(res.DuplicateKnownSites, "\n"))
		}
		if len(res.Sites) != len(knownFlockSites) {
			t.Errorf("discovered %d production fsutil.Flock* sites, want %d", len(res.Sites), len(knownFlockSites))
		}

		// Sanity-check that real nested lock edges were actually extracted so
		// the DAG check cannot pass vacuously on an empty graph.
		requiredEdges := [][2]string{
			{"epic_lifecycle", "lifecycle"},
			{"epic_lifecycle", "epic_opening"},
			{"epic_lifecycle", "handle"},
			{"epic_lifecycle", "hub_inbox"},
			{"epic_lifecycle", "trust"},
			{"epic_opening", "lifecycle"},
			{"handle", "lifecycle"},
			{"handle", "amq_registry"},
			{"handle", "ledger"},
			{"handle", "redelivery"},
			{"lifecycle", "ledger"},
			{"hub_inbox_op", "hub_inbox"},
			{"hub_inbox_op", "handle"},
			{"roster_sweep", "handle"},
			{"watch", "inject"},
			{"watch", "health"},
			{"inject", "lifecycle"},
			{"inject", "ledger"},
			{"consume", "lifecycle"},
			{"notify", "handle"},
		}
		for _, want := range requiredEdges {
			if _, ok := res.Edges[lockEdgeKey{Outer: want[0], Inner: want[1]}]; !ok {
				t.Errorf("expected real lock-order edge %s -> %s was not extracted", want[0], want[1])
			}
		}

		for _, key := range sortedEdgeKeys(res.Edges) {
			t.Logf("edge %s -> %s  (%s)", key.Outer, key.Inner, res.Edges[key])
		}

		if cycles := res.FindCycles(); len(cycles) > 0 {
			var buf strings.Builder
			for i, c := range cycles {
				fmt.Fprintf(&buf, "cycle #%d: %s\n", i+1, strings.Join(c.Domains, " -> "))
				for _, step := range c.Witnesses {
					fmt.Fprintf(&buf, "  %s\n", step)
				}
			}
			t.Fatalf("flock lock-order graph contains cycle(s):\n%s", buf.String())
		}

		if order, ok := res.TopologicalOrder(); !ok {
			t.Fatalf("expected topological order for acyclic graph")
		} else {
			t.Logf("verified %d flock sites across %d lock domains, %d edges, topological order: %s",
				len(res.Sites), len(res.Domains()), len(res.Edges), strings.Join(order, " -> "))
		}
	})

	t.Run("SyntheticDirectTwoLockCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func ab(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		cycles := res.FindCycles()
		if len(cycles) == 0 {
			t.Fatalf("expected A -> B -> A cycle, got none (edges: %v)", sortedEdgeKeys(res.Edges))
		}
		if !hasCycleContaining(cycles, "A", "B") {
			t.Fatalf("expected cycle containing A and B, got %+v", cycles)
		}
	})

	t.Run("SyntheticThreeLockInterproceduralInterfaceCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
type Runner interface {
	Run(ctx context.Context) error
}
type Concrete struct{}
func (Concrete) Run(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.FlockShared(ctx, "b") }
func lockC(ctx context.Context) (func(), error) { return fsutil.FlockDir(ctx, "c") }

func step1(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return helperB(ctx)
}
func helperB(ctx context.Context) error {
	u, err := lockB(ctx)
	if err != nil { return err }
	defer u()
	return helperC(ctx, Concrete{})
}
func helperC(ctx context.Context, r Runner) error {
	u, err := lockC(ctx)
	if err != nil { return err }
	defer u()
	return r.Run(ctx)
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
			"example/app.lockC": "C",
		})
		cycles := res.FindCycles()
		if !hasCycleContaining(cycles, "A", "B", "C") {
			t.Fatalf("expected 3-lock cycle A->B->C->A through interface dispatch, got %+v (edges: %v)", cycles, sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticSelfDeadlockAndDeferInLoop", func(t *testing.T) {
		resNested := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func outer(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return inner(ctx)
}
func inner(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
`,
			},
		}, map[string]string{"example/app.lockA": "A"})
		if !hasCycleContaining(resNested.FindCycles(), "A") {
			t.Fatalf("expected self-deadlock A->A from nested call, got edges %v", sortedEdgeKeys(resNested.Edges))
		}

		resLoop := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func badLoop(ctx context.Context, xs []int) error {
	for range xs {
		u, err := lockA(ctx)
		if err != nil { return err }
		defer u()
	}
	return nil
}
`,
			},
		}, map[string]string{"example/app.lockA": "A"})
		if !hasCycleContaining(resLoop.FindCycles(), "A") {
			t.Fatalf("expected self-deadlock A->A from defer unlock inside loop, got edges %v", sortedEdgeKeys(resLoop.Edges))
		}
	})

	t.Run("SyntheticClosureCallbackCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func withBForward(ctx context.Context, fn func() error) error {
	return withB(ctx, fn)
}
func withB(ctx context.Context, fn func() error) error {
	u, err := fsutil.Flock(ctx, "b")
	if err != nil { return err }
	defer u()
	return fn()
}
func caller(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return withBForward(ctx, func() error { return nil })
}
func badCallback(ctx context.Context) error {
	return withBForward(ctx, func() error {
		ua, err := lockA(ctx)
		if err != nil { return err }
		defer ua()
		return nil
	})
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.withB": "B",
		})
		if !hasCycleContaining(res.FindCycles(), "A", "B") {
			t.Fatalf("expected A->B->A cycle through forwarded callback closure, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticDeferClosureCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abViaDeferLIFO(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	// Runs BEFORE ua() in LIFO defer order, so B is acquired while A is still held.
	defer func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	}()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		if !hasCycleContaining(res.FindCycles(), "A", "B") {
			t.Fatalf("expected A->B->A cycle via LIFO defer closure, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticUnclassifiedFlockSite", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockKnown(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "k") }
func lockMystery(ctx context.Context) (func(), error) { return fsutil.FlockDir(ctx, "m") }
`,
			},
		}, map[string]string{
			"example/app.lockKnown": "known",
		})
		if len(res.UnclassifiedSites) != 1 || !strings.Contains(res.UnclassifiedSites[0], "lockMystery") {
			t.Fatalf("expected unclassified site for lockMystery, got %v", res.UnclassifiedSites)
		}
	})

	t.Run("SyntheticEarlyUnlockAndCorrelatedBranchAcyclic", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func sequential(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	ub()
	ua2, err := lockA(ctx)
	if err != nil { return err }
	defer ua2()
	return nil
}

func correlated(ctx context.Context, hasOp bool) error {
	var rec *int
	release := func() {}
	defer func() { release() }()
	if hasOp {
		u, err := lockA(ctx)
		if err != nil { return err }
		release = u
		v := 1
		rec = &v
	}
	if rec != nil {
		ub, err := lockB(ctx)
		if err != nil { return err }
		ub()
		release()
		release = func() {}
	} else {
		u, err := lockA(ctx)
		if err != nil { return err }
		u()
	}
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		if cycles := res.FindCycles(); len(cycles) > 0 {
			t.Fatalf("expected acyclic graph after early unlock and correlated branches, got %+v (edges: %v)", cycles, sortedEdgeKeys(res.Edges))
		}
		if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
			t.Fatalf("expected correlated branch to still extract real edge A -> B, got %v", sortedEdgeKeys(res.Edges))
		}
	})
}

// ---------------------------------------------------------------------------
// Package loading (stdlib-only: go list -export + go/parser + go/types)
// ---------------------------------------------------------------------------

type loadedPkg struct {
	importPath string
	pkg        *types.Package
	files      []*ast.File
	info       *types.Info
}

type loadedProgram struct {
	fset *token.FileSet
	pkgs []*loadedPkg
}

func (p *loadedProgram) loadedFiles() map[string]bool {
	out := map[string]bool{}
	for _, lp := range p.pkgs {
		for _, f := range lp.files {
			pos := p.fset.Position(f.Pos())
			if abs, err := filepath.Abs(pos.Filename); err == nil {
				out[abs] = true
			} else {
				out[pos.Filename] = true
			}
		}
	}
	return out
}

type goListPkg struct {
	Dir        string            `json:"Dir"`
	ImportPath string            `json:"ImportPath"`
	Name       string            `json:"Name"`
	GoFiles    []string          `json:"GoFiles"`
	Imports    []string          `json:"Imports"`
	ImportMap  map[string]string `json:"ImportMap"`
	Export     string            `json:"Export"`
}

func loadRepoProgram(repoRoot, modulePath string) (*loadedProgram, error) {
	cmd := exec.Command("go", "list", "-export", "-deps", "-json", "./cmd/...", "./internal/...")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go list -export -deps -json: %w\n%s", err, out)
	}
	allPkgs := map[string]goListPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p goListPkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		allPkgs[p.ImportPath] = p
	}

	isRepo := func(ip string) bool {
		return ip == modulePath || strings.HasPrefix(ip, modulePath+"/")
	}

	// Topological order of repository packages so each dependency is type-checked
	// before its importers.
	var order []string
	visited := map[string]bool{}
	var visit func(string)
	visit = func(ip string) {
		if visited[ip] || !isRepo(ip) {
			return
		}
		visited[ip] = true
		p := allPkgs[ip]
		for _, imp := range p.Imports {
			resolved := imp
			if mapped, ok := p.ImportMap[imp]; ok {
				resolved = mapped
			}
			visit(resolved)
		}
		order = append(order, ip)
	}
	repoPaths := make([]string, 0)
	for ip := range allPkgs {
		if isRepo(ip) {
			repoPaths = append(repoPaths, ip)
		}
	}
	sort.Strings(repoPaths)
	for _, ip := range repoPaths {
		visit(ip)
	}

	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	gcImp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		p, ok := allPkgs[path]
		if !ok || p.Export == "" {
			return nil, fmt.Errorf("no export file for %q", path)
		}
		return os.Open(p.Export)
	})

	prog := &loadedProgram{fset: fset}
	for _, ip := range order {
		meta := allPkgs[ip]
		if len(meta.GoFiles) == 0 {
			continue
		}
		files := make([]*ast.File, 0, len(meta.GoFiles))
		for _, name := range meta.GoFiles {
			full := filepath.Join(meta.Dir, name)
			f, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", full, err)
			}
			files = append(files, f)
		}
		info := newTypesInfo()
		cfg := types.Config{
			Importer: &repoImporter{
				importMap: meta.ImportMap,
				checked:   checked,
				fallback:  gcImp,
			},
		}
		pkg, err := cfg.Check(ip, fset, files, info)
		if err != nil {
			return nil, fmt.Errorf("type-check %s: %w", ip, err)
		}
		checked[ip] = pkg
		prog.pkgs = append(prog.pkgs, &loadedPkg{
			importPath: ip,
			pkg:        pkg,
			files:      files,
			info:       info,
		})
	}
	return prog, nil
}

type repoImporter struct {
	importMap map[string]string
	checked   map[string]*types.Package
	fallback  types.Importer
}

func (r *repoImporter) Import(path string) (*types.Package, error) {
	return r.ImportFrom(path, "", 0)
}

func (r *repoImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	resolved := path
	if mapped, ok := r.importMap[path]; ok {
		resolved = mapped
	}
	if pkg, ok := r.checked[resolved]; ok {
		return pkg, nil
	}
	return r.fallback.Import(resolved)
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
}

// scanAllDiskGoFilesForBypassFlocks parses every non-test .go file under cmd/
// and internal/ regardless of build tags so a Linux-only or non-darwin file
// cannot hide a direct syscall.Flock/unix.Flock or an unanalyzed fsutil.Flock*.
func scanAllDiskGoFilesForBypassFlocks(repoRoot string, loadedFiles map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	var violations []string
	fsutilDir := filepath.Join(repoRoot, "internal", "fsutil")
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			absPath, _ := filepath.Abs(path)
			inLoaded := loadedFiles[absPath]
			relDir := filepath.Dir(path)
			inFsutil := relDir == fsutilDir
			importsSysFlock := map[string]bool{}
			importsFsutil := map[string]bool{}
			for _, imp := range f.Imports {
				ip := strings.Trim(imp.Path.Value, `"`)
				name := filepath.Base(ip)
				if imp.Name != nil && imp.Name.Name != "" {
					name = imp.Name.Name
				}
				if ip == "syscall" || ip == "golang.org/x/sys/unix" {
					importsSysFlock[name] = true
				}
				if ip == repoFsutilPath {
					importsFsutil[name] = true
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkgIdent, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if !inFsutil && importsSysFlock[pkgIdent.Name] && sel.Sel.Name == "Flock" {
					pos := fset.Position(call.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: direct %s.Flock outside internal/fsutil", relPath(repoRoot, pos.Filename), pos.Line, pkgIdent.Name))
				}
				if !inLoaded && !inFsutil && importsFsutil[pkgIdent.Name] && (sel.Sel.Name == "Flock" || sel.Sel.Name == "FlockShared" || sel.Sel.Name == "FlockDir") {
					pos := fset.Position(call.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: build-tagged unanalyzed %s.%s call", relPath(repoRoot, pos.Filename), pos.Line, pkgIdent.Name, sel.Sel.Name))
				}
				return true
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return violations, nil
}

func relPath(root, full string) string {
	if r, err := filepath.Rel(root, full); err == nil {
		return r
	}
	return full
}

// ---------------------------------------------------------------------------
// Synthetic fixture loader for sensitivity / negative-control subtests
// ---------------------------------------------------------------------------

const syntheticFsutilSource = `package fsutil
import "context"
func Flock(ctx context.Context, path string) (func(), error) { return func() {}, nil }
func FlockShared(ctx context.Context, path string) (func(), error) { return func() {}, nil }
func FlockDir(ctx context.Context, dir string) (func(), error) { return func() {}, nil }
`

func analyzeSynthetic(t *testing.T, pkgs map[string]map[string]string, sites map[string]string) *lockOrderResult {
	t.Helper()
	all := map[string]map[string]string{
		"example/fsutil": {"fsutil.go": syntheticFsutilSource},
	}
	for ip, files := range pkgs {
		all[ip] = files
	}
	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	stdImp := importer.Default()

	pkgNames := make([]string, 0, len(all))
	for ip := range all {
		if ip != "example/fsutil" {
			pkgNames = append(pkgNames, ip)
		}
	}
	sort.Strings(pkgNames)
	order := append([]string{"example/fsutil"}, pkgNames...)

	prog := &loadedProgram{fset: fset}
	for _, ip := range order {
		fileMap := all[ip]
		names := make([]string, 0, len(fileMap))
		for name := range fileMap {
			names = append(names, name)
		}
		sort.Strings(names)
		files := make([]*ast.File, 0, len(names))
		for _, name := range names {
			f, err := parser.ParseFile(fset, ip+"/"+name, fileMap[name], 0)
			if err != nil {
				t.Fatalf("parse synthetic %s/%s: %v", ip, name, err)
			}
			files = append(files, f)
		}
		info := newTypesInfo()
		cfg := types.Config{
			Importer: &repoImporter{checked: checked, fallback: stdImp},
		}
		pkg, err := cfg.Check(ip, fset, files, info)
		if err != nil {
			t.Fatalf("type-check synthetic %s: %v", ip, err)
		}
		checked[ip] = pkg
		prog.pkgs = append(prog.pkgs, &loadedPkg{
			importPath: ip,
			pkg:        pkg,
			files:      files,
			info:       info,
		})
	}
	res, err := analyzeLockOrder(prog, "example/fsutil", sites)
	if err != nil {
		t.Fatalf("analyzeLockOrder: %v", err)
	}
	return res
}

func hasCycleContaining(cycles []lockCycle, domains ...string) bool {
	for _, c := range cycles {
		ok := true
		for _, d := range domains {
			if !slices.Contains(c.Domains, d) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Core static lock-order analyzer
// ---------------------------------------------------------------------------

type lockSite struct {
	EnclosingFunc string
	FlockFunc     string
	Domain        string
	Pos           token.Position
}

type lockEdgeKey struct {
	Outer string
	Inner string
}

type lockCycle struct {
	Domains   []string
	Witnesses []string
}

type lockOrderResult struct {
	Sites               []lockSite
	UnclassifiedSites   []string
	MissingKnownSites   []string
	DuplicateKnownSites []string
	RawFlockViolations  []string
	Edges               map[lockEdgeKey]string
}

func (r *lockOrderResult) Domains() []string {
	set := map[string]bool{}
	for _, s := range r.Sites {
		if s.Domain != "" {
			set[s.Domain] = true
		}
	}
	for k := range r.Edges {
		set[k.Outer] = true
		set[k.Inner] = true
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func sortedEdgeKeys(edges map[lockEdgeKey]string) []lockEdgeKey {
	keys := make([]lockEdgeKey, 0, len(edges))
	for k := range edges {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Outer != keys[j].Outer {
			return keys[i].Outer < keys[j].Outer
		}
		return keys[i].Inner < keys[j].Inner
	})
	return keys
}

func (r *lockOrderResult) FindCycles() []lockCycle {
	adj := map[string][]string{}
	domains := r.Domains()
	for _, k := range sortedEdgeKeys(r.Edges) {
		adj[k.Outer] = append(adj[k.Outer], k.Inner)
	}

	var cycles []lockCycle
	seenCycle := map[string]bool{}

	// Check self-loops explicitly first.
	for _, d := range domains {
		if w, ok := r.Edges[lockEdgeKey{Outer: d, Inner: d}]; ok {
			cycles = append(cycles, lockCycle{
				Domains:   []string{d, d},
				Witnesses: []string{fmt.Sprintf("%s -> %s: %s", d, d, w)},
			})
			seenCycle[d+"->"+d] = true
		}
	}

	// Find elementary cycles with DFS.
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := map[string]int{}
	var stack []string
	var dfs func(u string)
	dfs = func(u string) {
		state[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			if u == v {
				continue
			}
			if state[v] == visiting {
				idx := slices.Index(stack, v)
				path := append(slices.Clone(stack[idx:]), v)
				sig := canonicalCycleKey(path)
				if !seenCycle[sig] {
					seenCycle[sig] = true
					w := make([]string, 0, len(path)-1)
					for i := 0; i < len(path)-1; i++ {
						k := lockEdgeKey{Outer: path[i], Inner: path[i+1]}
						w = append(w, fmt.Sprintf("%s -> %s: %s", k.Outer, k.Inner, r.Edges[k]))
					}
					cycles = append(cycles, lockCycle{Domains: path, Witnesses: w})
				}
			} else if state[v] == unvisited {
				dfs(v)
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = done
	}
	for _, d := range domains {
		if state[d] == unvisited {
			dfs(d)
		}
	}
	return cycles
}

func canonicalCycleKey(path []string) string {
	nodes := path[:len(path)-1]
	best := 0
	for i := 1; i < len(nodes); i++ {
		if nodes[i] < nodes[best] {
			best = i
		}
	}
	rot := append(slices.Clone(nodes[best:]), nodes[:best]...)
	return strings.Join(rot, "->")
}

func (r *lockOrderResult) TopologicalOrder() ([]string, bool) {
	domains := r.Domains()
	inDeg := make(map[string]int, len(domains))
	adj := make(map[string][]string, len(domains))
	for _, d := range domains {
		inDeg[d] = 0
	}
	for _, k := range sortedEdgeKeys(r.Edges) {
		adj[k.Outer] = append(adj[k.Outer], k.Inner)
		inDeg[k.Inner]++
	}
	var ready []string
	for _, d := range domains {
		if inDeg[d] == 0 {
			ready = append(ready, d)
		}
	}
	sort.Strings(ready)
	var out []string
	for len(ready) > 0 {
		u := ready[0]
		ready = ready[1:]
		out = append(out, u)
		for _, v := range adj[u] {
			inDeg[v]--
			if inDeg[v] == 0 {
				ready = append(ready, v)
			}
		}
		sort.Strings(ready)
	}
	return out, len(out) == len(domains)
}

// funcID uniquely identifies a concrete function, method, or closure literal.
type funcID string

type funcEntry struct {
	id         funcID
	display    string
	pkg        *loadedPkg
	typeFunc   *types.Func // non-nil for FuncDecl
	decl       *ast.FuncDecl
	lit        *ast.FuncLit
	body       *ast.BlockStmt
	params     []*types.Var // ordered parameter vars
	returnsFn0 bool         // true if result 0 has signature func()
}

type heldCall struct {
	callee funcID
	outer  []string
	pos    token.Position
}

type directAcq struct {
	domain string
	pos    token.Position
}

type lockAnalyzer struct {
	prog       *loadedProgram
	fsutilPath string
	siteMap    map[string]string

	funcs       map[funcID]*funcEntry
	byTypeFunc  map[*types.Func]funcID
	byLit       map[*ast.FuncLit]funcID
	namedTypes  []*types.Named
	ifaceImpls  map[*types.Func][]funcID
	nextTok     int
	lockReturns map[funcID][]string // lock-acquiring helpers returning unlock func()

	// Outputs populated during intra-procedural analysis.
	sites         []lockSite
	matchedKnown  map[string]int
	unclassified  []string
	rawViolations []string

	directAcqs            map[funcID][]directAcq
	directEdges           map[lockEdgeKey]string
	allCalls              map[funcID]map[funcID]token.Position
	heldCalls             map[funcID][]heldCall
	paramCallbacks        map[funcID]map[int]map[string]bool // func -> paramIdx -> held domains
	paramCallbacksChanged bool
	litInitHeld           map[funcID]map[string]bool // closure -> inherited held domains from caller/callback
}

func analyzeLockOrder(prog *loadedProgram, fsutilPath string, siteMap map[string]string) (*lockOrderResult, error) {
	a := &lockAnalyzer{
		prog:           prog,
		fsutilPath:     fsutilPath,
		siteMap:        siteMap,
		funcs:          map[funcID]*funcEntry{},
		byTypeFunc:     map[*types.Func]funcID{},
		byLit:          map[*ast.FuncLit]funcID{},
		ifaceImpls:     map[*types.Func][]funcID{},
		lockReturns:    map[funcID][]string{},
		matchedKnown:   map[string]int{},
		directAcqs:     map[funcID][]directAcq{},
		directEdges:    map[lockEdgeKey]string{},
		allCalls:       map[funcID]map[funcID]token.Position{},
		heldCalls:      map[funcID][]heldCall{},
		paramCallbacks: map[funcID]map[int]map[string]bool{},
		litInitHeld:    map[funcID]map[string]bool{},
	}

	a.indexProgram()
	a.discoverDirectSites()
	a.computeLockReturners()

	// Fixed-point passes so locks held across callback invocations (including
	// multi-hop forwarded callbacks like Gate.Grant -> Gate.update -> Gate.change)
	// propagate into passed closures.
	for pass := 0; pass < 8; pass++ {
		a.resetPassState()
		for _, id := range a.sortedFuncIDs() {
			a.analyzeFunc(a.funcs[id])
		}
		litChanged := a.propagateCallbacksToClosures()
		if !a.paramCallbacksChanged && !litChanged {
			break
		}
	}

	// Build final lock-order graph combining direct edges and interprocedural
	// held-call edges.
	edges := map[lockEdgeKey]string{}
	for k, w := range a.directEdges {
		edges[k] = w
	}

	type reachInfo struct {
		domain string
		chain  string
	}
	reachCache := map[funcID]map[string]string{}
	computeReach := func(start funcID) map[string]string {
		if cached, ok := reachCache[start]; ok {
			return cached
		}
		found := map[string]string{}
		type qItem struct {
			id    funcID
			chain string
		}
		visited := map[funcID]bool{start: true}
		queue := []qItem{{id: start, chain: a.displayName(start)}}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, acq := range a.directAcqs[cur.id] {
				if _, exists := found[acq.domain]; !exists {
					found[acq.domain] = fmt.Sprintf("%s acquires %s at %s:%d", cur.chain, acq.domain, filepath.Base(acq.pos.Filename), acq.pos.Line)
				}
			}
			callees := make([]funcID, 0, len(a.allCalls[cur.id]))
			for next := range a.allCalls[cur.id] {
				callees = append(callees, next)
			}
			sort.Slice(callees, func(i, j int) bool { return callees[i] < callees[j] })
			for _, next := range callees {
				if !visited[next] {
					visited[next] = true
					queue = append(queue, qItem{
						id:    next,
						chain: cur.chain + " -> " + a.displayName(next),
					})
				}
			}
		}
		reachCache[start] = found
		return found
	}

	for _, callerID := range a.sortedFuncIDs() {
		for _, hc := range a.heldCalls[callerID] {
			reached := computeReach(hc.callee)
			for _, outer := range hc.outer {
				for inner, witness := range reached {
					k := lockEdgeKey{Outer: outer, Inner: inner}
					if _, exists := edges[k]; !exists {
						edges[k] = fmt.Sprintf("%s (%s:%d, holding %s) -> %s",
							a.displayName(callerID), filepath.Base(hc.pos.Filename), hc.pos.Line, outer, witness)
					}
				}
			}
		}
	}

	var missing, duplicates []string
	for name := range siteMap {
		switch a.matchedKnown[name] {
		case 0:
			missing = append(missing, name)
		case 1:
		default:
			duplicates = append(duplicates, fmt.Sprintf("%s (%d fsutil.Flock* calls)", name, a.matchedKnown[name]))
		}
	}
	sort.Strings(missing)
	sort.Strings(duplicates)
	sort.Strings(a.unclassified)
	sort.Strings(a.rawViolations)

	return &lockOrderResult{
		Sites:               a.sites,
		UnclassifiedSites:   a.unclassified,
		MissingKnownSites:   missing,
		DuplicateKnownSites: duplicates,
		RawFlockViolations:  a.rawViolations,
		Edges:               edges,
	}, nil
}

func (a *lockAnalyzer) resetPassState() {
	a.directAcqs = map[funcID][]directAcq{}
	a.directEdges = map[lockEdgeKey]string{}
	a.allCalls = map[funcID]map[funcID]token.Position{}
	a.heldCalls = map[funcID][]heldCall{}
	a.paramCallbacksChanged = false
}

func (a *lockAnalyzer) addParamCallbackHeld(fn funcID, paramIdx int, domains []string) {
	if len(domains) == 0 {
		return
	}
	if a.paramCallbacks[fn] == nil {
		a.paramCallbacks[fn] = map[int]map[string]bool{}
	}
	if a.paramCallbacks[fn][paramIdx] == nil {
		a.paramCallbacks[fn][paramIdx] = map[string]bool{}
	}
	for _, d := range domains {
		if !a.paramCallbacks[fn][paramIdx][d] {
			a.paramCallbacks[fn][paramIdx][d] = true
			a.paramCallbacksChanged = true
		}
	}
}

func (a *lockAnalyzer) sortedFuncIDs() []funcID {
	ids := make([]funcID, 0, len(a.funcs))
	for id := range a.funcs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (a *lockAnalyzer) displayName(id funcID) string {
	if fe, ok := a.funcs[id]; ok {
		return fe.display
	}
	return string(id)
}

func (a *lockAnalyzer) indexProgram() {
	for _, lp := range a.prog.pkgs {
		scope := lp.pkg.Scope()
		for _, name := range scope.Names() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
				if named, ok := tn.Type().(*types.Named); ok {
					if _, isIface := named.Underlying().(*types.Interface); !isIface {
						a.namedTypes = append(a.namedTypes, named)
					}
				}
			}
		}
		for _, file := range lp.files {
			for _, decl := range file.Decls {
				fnDecl, ok := decl.(*ast.FuncDecl)
				if !ok || fnDecl.Body == nil {
					continue
				}
				obj, ok := lp.info.Defs[fnDecl.Name].(*types.Func)
				if !ok {
					continue
				}
				full := canonicalFuncName(obj)
				id := funcID(full)
				sig := obj.Type().(*types.Signature)
				fe := &funcEntry{
					id:         id,
					display:    shortFuncName(obj),
					pkg:        lp,
					typeFunc:   obj,
					decl:       fnDecl,
					body:       fnDecl.Body,
					params:     extractParams(sig),
					returnsFn0: returnsUnlockFunc(sig),
				}
				a.funcs[id] = fe
				a.byTypeFunc[obj] = id

				// Index nested closures inside this function.
				ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
					lit, ok := n.(*ast.FuncLit)
					if !ok || lit.Body == nil {
						return true
					}
					pos := a.prog.fset.Position(lit.Pos())
					litID := funcID(fmt.Sprintf("%s$lit@%s:%d:%d", full, filepath.Base(pos.Filename), pos.Line, pos.Column))
					sig, _ := lp.info.Types[lit].Type.(*types.Signature)
					a.funcs[litID] = &funcEntry{
						id:         litID,
						display:    fmt.Sprintf("%s$func@%d", shortFuncName(obj), pos.Line),
						pkg:        lp,
						lit:        lit,
						body:       lit.Body,
						params:     extractParams(sig),
						returnsFn0: returnsUnlockFunc(sig),
					}
					a.byLit[lit] = litID
					return true
				})
			}
		}
	}
}

func extractParams(sig *types.Signature) []*types.Var {
	if sig == nil || sig.Params() == nil {
		return nil
	}
	out := make([]*types.Var, sig.Params().Len())
	for i := 0; i < sig.Params().Len(); i++ {
		out[i] = sig.Params().At(i)
	}
	return out
}

func returnsUnlockFunc(sig *types.Signature) bool {
	if sig == nil || sig.Results() == nil || sig.Results().Len() == 0 {
		return false
	}
	res0, ok := sig.Results().At(0).Type().Underlying().(*types.Signature)
	return ok && res0.Params().Len() == 0 && res0.Results().Len() == 0
}

func canonicalFuncName(fn *types.Func) string {
	sig := fn.Type().(*types.Signature)
	if recv := sig.Recv(); recv != nil {
		t := recv.Type()
		prefix := ""
		if ptr, ok := t.(*types.Pointer); ok {
			prefix = "*"
			t = ptr.Elem()
		}
		if named, ok := t.(*types.Named); ok {
			pkgPath := ""
			if named.Obj().Pkg() != nil {
				pkgPath = named.Obj().Pkg().Path() + "."
			}
			return fmt.Sprintf("(%s%s%s).%s", prefix, pkgPath, named.Obj().Name(), fn.Name())
		}
	}
	if fn.Pkg() != nil {
		return fn.Pkg().Path() + "." + fn.Name()
	}
	return fn.FullName()
}

func shortFuncName(fn *types.Func) string {
	full := canonicalFuncName(fn)
	return strings.ReplaceAll(full, repoModulePath+"/", "")
}

func (a *lockAnalyzer) resolveInterfaceMethod(ifaceMethod *types.Func) []funcID {
	if cached, ok := a.ifaceImpls[ifaceMethod]; ok {
		return cached
	}
	sig := ifaceMethod.Type().(*types.Signature)
	recv := sig.Recv()
	if recv == nil {
		return nil
	}
	iface, ok := recv.Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var out []funcID
	seen := map[funcID]bool{}
	for _, named := range a.namedTypes {
		for _, candidate := range []types.Type{named, types.NewPointer(named)} {
			if !types.Implements(candidate, iface) {
				continue
			}
			obj, _, _ := types.LookupFieldOrMethod(candidate, true, ifaceMethod.Pkg(), ifaceMethod.Name())
			fn, ok := obj.(*types.Func)
			if !ok {
				continue
			}
			if id, exists := a.byTypeFunc[fn]; exists && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	a.ifaceImpls[ifaceMethod] = out
	return out
}

func (a *lockAnalyzer) fsutilCallKind(info *types.Info, call *ast.CallExpr) (string, bool) {
	fn := calledTypesFunc(info, call.Fun)
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	if fn.Pkg().Path() == a.fsutilPath {
		switch fn.Name() {
		case "Flock", "FlockShared", "FlockDir":
			return fn.Name(), true
		}
	}
	return "", false
}

func (a *lockAnalyzer) isRawSysFlock(info *types.Info, call *ast.CallExpr) (string, bool) {
	fn := calledTypesFunc(info, call.Fun)
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	if (fn.Pkg().Path() == "syscall" || fn.Pkg().Path() == "golang.org/x/sys/unix") && fn.Name() == "Flock" {
		return fn.Pkg().Path() + ".Flock", true
	}
	return "", false
}

func calledTypesFunc(info *types.Info, fun ast.Expr) *types.Func {
	switch x := fun.(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[x].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[x]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if fn, ok := info.Uses[x.Sel].(*types.Func); ok {
			return fn
		}
	case *ast.ParenExpr:
		return calledTypesFunc(info, x.X)
	}
	return nil
}

func (a *lockAnalyzer) discoverDirectSites() {
	for _, id := range a.sortedFuncIDs() {
		fe := a.funcs[id]
		if fe.pkg.importPath == a.fsutilPath {
			continue
		}
		if fe.lit != nil {
			// Checked via enclosing FuncDecl walk below so closures don't get double-counted.
			continue
		}
		enclosingName := canonicalFuncName(fe.typeFunc)
		ast.Inspect(fe.body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if raw, ok := a.isRawSysFlock(fe.pkg.info, call); ok {
				pos := a.prog.fset.Position(call.Pos())
				a.rawViolations = append(a.rawViolations, fmt.Sprintf("%s:%d in %s: direct %s", filepath.Base(pos.Filename), pos.Line, enclosingName, raw))
			}
			flockName, ok := a.fsutilCallKind(fe.pkg.info, call)
			if !ok {
				return true
			}
			pos := a.prog.fset.Position(call.Pos())
			domain, known := a.siteMap[enclosingName]
			if !known {
				a.unclassified = append(a.unclassified, fmt.Sprintf("%s:%d: %s calls fsutil.%s", filepath.Base(pos.Filename), pos.Line, enclosingName, flockName))
			} else {
				a.matchedKnown[enclosingName]++
			}
			a.sites = append(a.sites, lockSite{
				EnclosingFunc: enclosingName,
				FlockFunc:     "fsutil." + flockName,
				Domain:        domain,
				Pos:           pos,
			})
			return true
		})
	}
}

// computeLockReturners finds every function/method whose return value 0 is an
// unlock func() obtained from fsutil.Flock* or another lock-returning helper.
func (a *lockAnalyzer) computeLockReturners() {
	for changed := true; changed; {
		changed = false
		for _, id := range a.sortedFuncIDs() {
			fe := a.funcs[id]
			if fe.pkg.importPath == a.fsutilPath || !fe.returnsFn0 {
				continue
			}
			enclosingName := ""
			if fe.typeFunc != nil {
				enclosingName = canonicalFuncName(fe.typeFunc)
			}
			varDomains := map[*types.Var]map[string]bool{}
			returned := map[string]bool{}
			ast.Inspect(fe.body, func(n ast.Node) bool {
				if _, isLit := n.(*ast.FuncLit); isLit {
					return false
				}
				switch s := n.(type) {
				case *ast.AssignStmt:
					if len(s.Rhs) == 1 && len(s.Lhs) >= 1 {
						if call, ok := s.Rhs[0].(*ast.CallExpr); ok {
							if doms := a.returnedDomainsOfCall(fe.pkg.info, enclosingName, call); len(doms) > 0 {
								if v := identVar(fe.pkg.info, s.Lhs[0]); v != nil {
									addDomains(varDomains, v, doms)
								}
							}
						} else if src := identVar(fe.pkg.info, s.Rhs[0]); src != nil {
							if dst := identVar(fe.pkg.info, s.Lhs[0]); dst != nil {
								addDomains(varDomains, dst, mapKeys(varDomains[src]))
							}
						}
					}
				case *ast.ReturnStmt:
					if len(s.Results) == 0 {
						return true
					}
					if call, ok := s.Results[0].(*ast.CallExpr); ok {
						for _, d := range a.returnedDomainsOfCall(fe.pkg.info, enclosingName, call) {
							returned[d] = true
						}
					} else if v := identVar(fe.pkg.info, s.Results[0]); v != nil {
						for d := range varDomains[v] {
							returned[d] = true
						}
					}
				}
				return true
			})
			if len(returned) > 0 {
				prev := a.lockReturns[id]
				merged := mergeSortedStrings(prev, mapKeys(returned))
				if !slices.Equal(prev, merged) {
					a.lockReturns[id] = merged
					changed = true
				}
			}
		}
	}
}

func (a *lockAnalyzer) returnedDomainsOfCall(info *types.Info, enclosingName string, call *ast.CallExpr) []string {
	if _, ok := a.fsutilCallKind(info, call); ok {
		if dom, known := a.siteMap[enclosingName]; known && dom != "" {
			return []string{dom}
		}
		return []string{"<unclassified:" + enclosingName + ">"}
	}
	fn := calledTypesFunc(info, call.Fun)
	if fn == nil {
		return nil
	}
	if id, ok := a.byTypeFunc[fn]; ok {
		return a.lockReturns[id]
	}
	return nil
}

// ---------------------------------------------------------------------------
// Path-sensitive intra-procedural lock-liveness abstract interpreter
// ---------------------------------------------------------------------------

type triState uint8

const (
	triUnknown triState = iota
	triFalse
	triTrue
)

type deferItem struct {
	call *ast.CallExpr
}

type execState struct {
	active    map[int]string              // token ID -> lock domain
	varTok    map[*types.Var]map[int]bool // unlock var -> token IDs
	varFunc   map[*types.Var][]funcID     // local func var -> known targets
	errGuard  map[*types.Var]int          // err var from lock acquire -> token ID
	nilness   map[*types.Var]triState     // triTrue = non-nil, triFalse = nil
	boolFacts map[string]triState         // condKey -> known truth value
	defers    []deferItem
	returned  bool
}

func newExecState(initHeld map[string]bool) *execState {
	s := &execState{
		active:    map[int]string{},
		varTok:    map[*types.Var]map[int]bool{},
		varFunc:   map[*types.Var][]funcID{},
		errGuard:  map[*types.Var]int{},
		nilness:   map[*types.Var]triState{},
		boolFacts: map[string]triState{},
	}
	tok := -1
	for _, d := range mapKeys(initHeld) {
		s.active[tok] = d
		tok--
	}
	return s
}

func (s *execState) clone() *execState {
	c := &execState{
		active:    make(map[int]string, len(s.active)),
		varTok:    make(map[*types.Var]map[int]bool, len(s.varTok)),
		varFunc:   make(map[*types.Var][]funcID, len(s.varFunc)),
		errGuard:  make(map[*types.Var]int, len(s.errGuard)),
		nilness:   make(map[*types.Var]triState, len(s.nilness)),
		boolFacts: make(map[string]triState, len(s.boolFacts)),
		defers:    slices.Clone(s.defers),
		returned:  s.returned,
	}
	for k, v := range s.active {
		c.active[k] = v
	}
	for k, set := range s.varTok {
		cp := make(map[int]bool, len(set))
		for t := range set {
			cp[t] = true
		}
		c.varTok[k] = cp
	}
	for k, v := range s.varFunc {
		c.varFunc[k] = slices.Clone(v)
	}
	for k, v := range s.errGuard {
		c.errGuard[k] = v
	}
	for k, v := range s.nilness {
		c.nilness[k] = v
	}
	for k, v := range s.boolFacts {
		c.boolFacts[k] = v
	}
	return c
}

func (s *execState) activeDomains() []string {
	set := map[string]bool{}
	for _, d := range s.active {
		set[d] = true
	}
	return mapKeys(set)
}

func (s *execState) releaseVar(v *types.Var) {
	toks := s.varTok[v]
	for t := range toks {
		delete(s.active, t)
		for _, other := range s.varTok {
			delete(other, t)
		}
	}
	delete(s.varTok, v)
}

func (s *execState) releaseToken(t int) {
	delete(s.active, t)
	for _, set := range s.varTok {
		delete(set, t)
	}
}

func (s *execState) lockSignature() string {
	var parts []string
	parts = append(parts, "A:"+strings.Join(s.activeDomains(), ","))
	var varParts []string
	for v, toks := range s.varTok {
		domSet := map[string]bool{}
		for t := range toks {
			if d, ok := s.active[t]; ok {
				domSet[d] = true
			}
		}
		if len(domSet) > 0 {
			varParts = append(varParts, fmt.Sprintf("%s@%d=%s", v.Name(), v.Pos(), strings.Join(mapKeys(domSet), ",")))
		}
	}
	sort.Strings(varParts)
	if len(varParts) > 0 {
		parts = append(parts, "V:"+strings.Join(varParts, ";"))
	}
	return strings.Join(parts, "|")
}

// mergeStates collapses states that hold the exact same lock set and unlock
// variable bindings, keeping only path facts that agree across merged states.
// States with different active lock sets stay distinct so correlated guards
// (such as `if rec != nil { release() }` or `if r.DryRun { return }`) remain
// path-sensitive without exponential blowup.
func mergeStates(in []*execState) []*execState {
	var live []*execState
	for _, s := range in {
		if !s.returned {
			live = append(live, s)
		}
	}
	if len(live) <= 1 {
		return live
	}
	groups := map[string][]*execState{}
	var keys []string
	for _, s := range live {
		k := s.lockSignature()
		if _, exists := groups[k]; !exists {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], s)
	}
	sort.Strings(keys)
	out := make([]*execState, 0, len(keys))
	for _, k := range keys {
		g := groups[k]
		if len(g) == 1 {
			out = append(out, g[0])
			continue
		}
		m := g[0].clone()
		for _, other := range g[1:] {
			for v, st := range m.nilness {
				if other.nilness[v] != st {
					delete(m.nilness, v)
				}
			}
			for b, st := range m.boolFacts {
				if other.boolFacts[b] != st {
					delete(m.boolFacts, b)
				}
			}
			for v, fns := range other.varFunc {
				m.varFunc[v] = mergeFuncIDs(m.varFunc[v], fns)
			}
			for v, tok := range m.errGuard {
				if other.errGuard[v] != tok {
					delete(m.errGuard, v)
				}
			}
		}
		out = append(out, m)
	}
	return out
}

func (a *lockAnalyzer) analyzeFunc(fe *funcEntry) {
	if fe.pkg.importPath == a.fsutilPath {
		return
	}
	// Lock-returning helpers are analyzed when called by their callers; still
	// check whether a helper acquires another lock internally before returning.
	initHeld := a.litInitHeld[fe.id]
	states := []*execState{newExecState(initHeld)}
	states = a.execStmts(fe, fe.body.List, states, nil)
	// Implicit return at end of function runs deferred calls in LIFO order.
	for _, s := range states {
		if !s.returned {
			a.runDefers(fe, s)
		}
	}
}

type loopExits struct {
	breaks    []*execState
	continues []*execState
}

func (a *lockAnalyzer) execStmts(fe *funcEntry, stmts []ast.Stmt, states []*execState, loop *loopExits) []*execState {
	for _, stmt := range stmts {
		if len(states) == 0 {
			break
		}
		states = a.execStmt(fe, stmt, states, loop)
		states = mergeStates(states)
	}
	return states
}

func (a *lockAnalyzer) execStmt(fe *funcEntry, stmt ast.Stmt, states []*execState, loop *loopExits) []*execState {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return a.execStmts(fe, s.List, states, loop)

	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					v, _ := fe.pkg.info.Defs[name].(*types.Var)
					if i < len(vs.Values) {
						for _, st := range states {
							a.evalExpr(fe, vs.Values[i], st)
							if v != nil {
								a.updateVarFromExpr(fe, st, v, vs.Values[i])
							}
						}
					} else if v != nil {
						for _, st := range states {
							st.nilness[v] = triFalse // zero value: nil for pointer/func/slice/iface
							if isBoolType(v.Type()) {
								st.boolFacts[varFactKey(v)] = triFalse
							}
						}
					}
				}
			}
		}
		return states

	case *ast.AssignStmt:
		for _, st := range states {
			a.execAssign(fe, s, st)
		}
		return states

	case *ast.ExprStmt:
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return states

	case *ast.DeferStmt:
		for _, st := range states {
			// Evaluate deferred call arguments eagerly (Go evaluates defer args
			// at the defer statement, not at function return).
			for _, arg := range s.Call.Args {
				a.evalExpr(fe, arg, st)
			}
			st.defers = append(st.defers, deferItem{call: s.Call})
		}
		return states

	case *ast.GoStmt:
		for _, st := range states {
			for _, arg := range s.Call.Args {
				a.evalExpr(fe, arg, st)
			}
			// Detached goroutine runs asynchronously: do not inherit outer locks.
		}
		return states

	case *ast.ReturnStmt:
		// If this function is a lock-returning helper, `return fsutil.Flock(...)`
		// or `return lockHelper(...)` hands the lock to the caller rather than
		// holding it locally; still evaluate non-returning expressions.
		for _, st := range states {
			for i, resExpr := range s.Results {
				if i == 0 && fe.returnsFn0 {
					if call, ok := resExpr.(*ast.CallExpr); ok && len(a.returnedDomainsOfCall(fe.pkg.info, a.enclosingDeclName(fe), call)) > 0 {
						for _, arg := range call.Args {
							a.evalExpr(fe, arg, st)
						}
						continue
					}
				}
				a.evalExpr(fe, resExpr, st)
			}
			a.runDefers(fe, st)
			st.returned = true
		}
		return nil

	case *ast.IfStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		var thenIn, elseIn []*execState
		for _, st := range states {
			a.evalExpr(fe, s.Cond, st)
			tSt, fSt := a.splitOnCond(fe, s.Cond, st)
			if tSt != nil {
				thenIn = append(thenIn, tSt)
			}
			if fSt != nil {
				elseIn = append(elseIn, fSt)
			}
		}
		thenOut := a.execStmts(fe, s.Body.List, mergeStates(thenIn), loop)
		var elseOut []*execState
		if s.Else != nil {
			elseOut = a.execStmt(fe, s.Else, mergeStates(elseIn), loop)
		} else {
			elseOut = elseIn
		}
		return mergeStates(append(thenOut, elseOut...))

	case *ast.SwitchStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		if s.Tag != nil {
			for _, st := range states {
				a.evalExpr(fe, s.Tag, st)
			}
		}
		var out []*execState
		remaining := states
		hasDefault := false
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CaseClause)
			if !ok {
				continue
			}
			if len(cc.List) == 0 {
				hasDefault = true
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(remaining), loop)...)
				remaining = nil
				continue
			}
			if s.Tag == nil && len(cc.List) == 1 {
				var matched, nextRem []*execState
				for _, st := range remaining {
					a.evalExpr(fe, cc.List[0], st)
					tSt, fSt := a.splitOnCond(fe, cc.List[0], st)
					if tSt != nil {
						matched = append(matched, tSt)
					}
					if fSt != nil {
						nextRem = append(nextRem, fSt)
					}
				}
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(matched), loop)...)
				remaining = nextRem
			} else {
				var cloned []*execState
				for _, st := range remaining {
					c := st.clone()
					for _, expr := range cc.List {
						a.evalExpr(fe, expr, c)
					}
					cloned = append(cloned, c)
				}
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(cloned), loop)...)
			}
		}
		if !hasDefault {
			out = append(out, remaining...)
		}
		return mergeStates(out)

	case *ast.TypeSwitchStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		if s.Assign != nil {
			states = a.execStmt(fe, s.Assign, states, loop)
		}
		var out []*execState
		hasDefault := false
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CaseClause)
			if !ok {
				continue
			}
			if len(cc.List) == 0 {
				hasDefault = true
			}
			cloned := make([]*execState, len(states))
			for i, st := range states {
				cloned[i] = st.clone()
			}
			out = append(out, a.execStmts(fe, cc.Body, cloned, loop)...)
		}
		if !hasDefault {
			out = append(out, states...)
		}
		return mergeStates(out)

	case *ast.SelectStmt:
		var out []*execState
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CommClause)
			if !ok {
				continue
			}
			cloned := make([]*execState, len(states))
			for i, st := range states {
				cloned[i] = st.clone()
			}
			if cc.Comm != nil {
				cloned = a.execStmt(fe, cc.Comm, cloned, loop)
			}
			out = append(out, a.execStmts(fe, cc.Body, cloned, loop)...)
		}
		return mergeStates(out)

	case *ast.ForStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		return a.execLoop(fe, s.Cond, s.Post, s.Body, states)

	case *ast.RangeStmt:
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return a.execLoop(fe, nil, nil, s.Body, states)

	case *ast.BranchStmt:
		if loop == nil {
			return states
		}
		switch s.Tok {
		case token.BREAK:
			loop.breaks = append(loop.breaks, states...)
			return nil
		case token.CONTINUE:
			loop.continues = append(loop.continues, states...)
			return nil
		}
		return states

	case *ast.LabeledStmt:
		return a.execStmt(fe, s.Stmt, states, loop)

	case *ast.IncDecStmt:
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return states

	case *ast.SendStmt:
		for _, st := range states {
			a.evalExpr(fe, s.Chan, st)
			a.evalExpr(fe, s.Value, st)
		}
		return states

	default:
		return states
	}
}

func (a *lockAnalyzer) execLoop(fe *funcEntry, cond ast.Expr, post ast.Stmt, body *ast.BlockStmt, entry []*execState) []*execState {
	// Run loop body up to 3 iterations (fixed point over active lock sets):
	// if a lock is acquired inside the loop and never unlocked (e.g., via defer),
	// iteration 2 enters with that lock still active and immediately reports L -> L.
	var exits []*execState
	cur := mergeStates(entry)
	seenSigs := map[string]bool{}
	for _, st := range cur {
		exits = append(exits, st.clone())
		seenSigs[st.lockSignature()] = true
	}
	for iter := 0; iter < 3 && len(cur) > 0; iter++ {
		if cond != nil {
			for _, st := range cur {
				a.evalExpr(fe, cond, st)
			}
		}
		innerLoop := &loopExits{}
		bodyIn := make([]*execState, len(cur))
		for i, st := range cur {
			bodyIn[i] = st.clone()
		}
		end := a.execStmts(fe, body.List, bodyIn, innerLoop)
		exits = append(exits, innerLoop.breaks...)
		cont := mergeStates(append(end, innerLoop.continues...))
		if post != nil {
			cont = a.execStmt(fe, post, cont, nil)
		}
		exits = append(exits, cont...)

		var next []*execState
		for _, st := range cont {
			sig := st.lockSignature()
			if !seenSigs[sig] {
				seenSigs[sig] = true
				next = append(next, st)
			} else if iter == 0 {
				// Always run at least a second iteration for loops that hold a
				// lock acquired on iteration 1 even if the signature matched.
				if len(st.active) > 0 {
					next = append(next, st)
				}
			}
		}
		cur = mergeStates(next)
	}
	return mergeStates(exits)
}

func (a *lockAnalyzer) execAssign(fe *funcEntry, s *ast.AssignStmt, st *execState) {
	// Handle single multi-return call: `unlock, err := LockX(...)`
	if len(s.Rhs) == 1 {
		if call, ok := s.Rhs[0].(*ast.CallExpr); ok {
			if doms := a.returnedDomainsOfCall(fe.pkg.info, a.enclosingDeclName(fe), call); len(doms) > 0 {
				for _, arg := range call.Args {
					a.evalExpr(fe, arg, st)
				}
				pos := a.prog.fset.Position(call.Pos())
				unlockVar := identVar(fe.pkg.info, s.Lhs[0])
				var errVar *types.Var
				if len(s.Lhs) >= 2 {
					errVar = identVar(fe.pkg.info, s.Lhs[1])
				}
				if unlockVar != nil {
					delete(st.varTok, unlockVar)
					delete(st.varFunc, unlockVar)
				}
				for _, d := range doms {
					a.recordAcquire(fe, st, d, pos)
					a.nextTok++
					tok := a.nextTok
					st.active[tok] = d
					if unlockVar != nil {
						if st.varTok[unlockVar] == nil {
							st.varTok[unlockVar] = map[int]bool{}
						}
						st.varTok[unlockVar][tok] = true
						st.nilness[unlockVar] = triTrue
					}
					if errVar != nil {
						st.errGuard[errVar] = tok
					}
				}
				return
			}
		}
	}

	// Normal assignments: evaluate RHS expressions, then update LHS bindings.
	for _, rhs := range s.Rhs {
		a.evalExpr(fe, rhs, st)
	}
	for i, lhs := range s.Lhs {
		v := identVar(fe.pkg.info, lhs)
		if v == nil {
			continue
		}
		delete(st.errGuard, v)
		if i < len(s.Rhs) {
			a.updateVarFromExpr(fe, st, v, s.Rhs[i])
		} else {
			delete(st.nilness, v)
			delete(st.boolFacts, varFactKey(v))
		}
	}
}

func (a *lockAnalyzer) updateVarFromExpr(fe *funcEntry, st *execState, dst *types.Var, rhs ast.Expr) {
	delete(st.varTok, dst)
	delete(st.varFunc, dst)
	delete(st.nilness, dst)
	delete(st.boolFacts, varFactKey(dst))

	switch x := rhs.(type) {
	case *ast.Ident:
		if x.Name == "nil" {
			st.nilness[dst] = triFalse
			return
		}
		if x.Name == "true" {
			st.boolFacts[varFactKey(dst)] = triTrue
			return
		}
		if x.Name == "false" {
			st.boolFacts[varFactKey(dst)] = triFalse
			return
		}
		if src := identVar(fe.pkg.info, x); src != nil {
			if toks, ok := st.varTok[src]; ok && len(toks) > 0 {
				cp := make(map[int]bool, len(toks))
				for t := range toks {
					cp[t] = true
				}
				st.varTok[dst] = cp
			}
			if fns, ok := st.varFunc[src]; ok {
				st.varFunc[dst] = slices.Clone(fns)
			}
			if n, ok := st.nilness[src]; ok {
				st.nilness[dst] = n
			}
			if b, ok := st.boolFacts[varFactKey(src)]; ok {
				st.boolFacts[varFactKey(dst)] = b
			}
		} else if fn, ok := fe.pkg.info.Uses[x].(*types.Func); ok {
			if id, exists := a.byTypeFunc[fn]; exists {
				st.varFunc[dst] = []funcID{id}
			}
			st.nilness[dst] = triTrue
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			st.nilness[dst] = triTrue
		}
	case *ast.CompositeLit:
		st.nilness[dst] = triTrue
	case *ast.FuncLit:
		st.nilness[dst] = triTrue
		if id, ok := a.byLit[x]; ok {
			st.varFunc[dst] = []funcID{id}
		}
	case *ast.SelectorExpr:
		if fn := calledTypesFunc(fe.pkg.info, x); fn != nil {
			if id, exists := a.byTypeFunc[fn]; exists {
				st.varFunc[dst] = []funcID{id}
			}
			st.nilness[dst] = triTrue
		}
	}
}

func (a *lockAnalyzer) splitOnCond(fe *funcEntry, cond ast.Expr, st *execState) (thenSt, elseSt *execState) {
	switch c := cond.(type) {
	case *ast.ParenExpr:
		return a.splitOnCond(fe, c.X, st)

	case *ast.UnaryExpr:
		if c.Op == token.NOT {
			t, f := a.splitOnCond(fe, c.X, st)
			return f, t
		}

	case *ast.BinaryExpr:
		if c.Op == token.EQL || c.Op == token.NEQ {
			v, isNilCmp := nilCompareVar(fe.pkg.info, c)
			if isNilCmp && v != nil {
				// Special handling for `err != nil` / `err == nil` guarding a
				// lock acquisition: on the error branch, the lock was NOT acquired.
				if tok, guarded := st.errGuard[v]; guarded {
					tSt, fSt := st.clone(), st.clone()
					if c.Op == token.NEQ {
						// err != nil -> then is error (not locked), else is ok (locked)
						tSt.releaseToken(tok)
						delete(tSt.errGuard, v)
						delete(fSt.errGuard, v)
					} else {
						// err == nil -> then is ok (locked), else is error (not locked)
						fSt.releaseToken(tok)
						delete(tSt.errGuard, v)
						delete(fSt.errGuard, v)
					}
					return tSt, fSt
				}
				wantNonNil := c.Op == token.NEQ
				cur := st.nilness[v]
				if cur == triTrue {
					if wantNonNil {
						return st.clone(), nil
					}
					return nil, st.clone()
				}
				if cur == triFalse {
					if wantNonNil {
						return nil, st.clone()
					}
					return st.clone(), nil
				}
				tSt, fSt := st.clone(), st.clone()
				if wantNonNil {
					tSt.nilness[v] = triTrue
					fSt.nilness[v] = triFalse
				} else {
					tSt.nilness[v] = triFalse
					fSt.nilness[v] = triTrue
				}
				return tSt, fSt
			}
		}
		if c.Op == token.LAND {
			// If LHS is known false, whole && is false.
			tL, _ := a.splitOnCond(fe, c.X, st)
			if tL == nil {
				return nil, st.clone()
			}
			tR, _ := a.splitOnCond(fe, c.Y, tL)
			if tR == nil {
				return nil, st.clone()
			}
			// Else branch could fail either LHS or RHS; keep conservative clone.
			return tR, st.clone()
		}
		if c.Op == token.LOR {
			// If either side is known true, whole || is true.
			tL, fL := a.splitOnCond(fe, c.X, st)
			if fL == nil {
				return tL, nil
			}
			_, fR := a.splitOnCond(fe, c.Y, fL)
			if fR == nil {
				return st.clone(), nil
			}
			return st.clone(), fR
		}
	}

	if key, ok := boolCondKey(fe.pkg.info, cond); ok {
		cur := st.boolFacts[key]
		if cur == triTrue {
			return st.clone(), nil
		}
		if cur == triFalse {
			return nil, st.clone()
		}
		tSt, fSt := st.clone(), st.clone()
		tSt.boolFacts[key] = triTrue
		fSt.boolFacts[key] = triFalse
		return tSt, fSt
	}
	return st.clone(), st.clone()
}

func nilCompareVar(info *types.Info, bin *ast.BinaryExpr) (*types.Var, bool) {
	if isNilIdent(bin.Y) {
		return identVar(info, bin.X), true
	}
	if isNilIdent(bin.X) {
		return identVar(info, bin.Y), true
	}
	return nil, false
}

func isNilIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "nil"
}

func isBoolType(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Bool
}

func varFactKey(v *types.Var) string {
	return fmt.Sprintf("v:%s@%d", v.Name(), v.Pos())
}

func boolCondKey(info *types.Info, e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident:
		if v := identVar(info, x); v != nil && isBoolType(v.Type()) {
			return varFactKey(v), true
		}
	case *ast.SelectorExpr:
		if tv, ok := info.Types[x]; ok && tv.Type != nil && isBoolType(tv.Type) {
			if base, ok := exprRootKey(info, x.X); ok {
				return base + "." + x.Sel.Name, true
			}
		}
	}
	return "", false
}

func exprRootKey(info *types.Info, e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident:
		if v := identVar(info, x); v != nil {
			return varFactKey(v), true
		}
	case *ast.SelectorExpr:
		if base, ok := exprRootKey(info, x.X); ok {
			return base + "." + x.Sel.Name, true
		}
	}
	return "", false
}

func (a *lockAnalyzer) runDefers(fe *funcEntry, st *execState) {
	for i := len(st.defers) - 1; i >= 0; i-- {
		a.evalCall(fe, st.defers[i].call, st, true)
	}
}

func (a *lockAnalyzer) evalExpr(fe *funcEntry, expr ast.Expr, st *execState) {
	if expr == nil {
		return
	}
	switch x := expr.(type) {
	case *ast.CallExpr:
		a.evalCall(fe, x, st, false)
	case *ast.FuncLit:
		// Closure definition alone does not execute its body yet.
	case *ast.UnaryExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.BinaryExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Y, st)
	case *ast.ParenExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.SelectorExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.IndexExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Index, st)
	case *ast.IndexListExpr:
		a.evalExpr(fe, x.X, st)
		for _, idx := range x.Indices {
			a.evalExpr(fe, idx, st)
		}
	case *ast.SliceExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Low, st)
		a.evalExpr(fe, x.High, st)
		a.evalExpr(fe, x.Max, st)
	case *ast.TypeAssertExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.StarExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.CompositeLit:
		for _, elt := range x.Elts {
			a.evalExpr(fe, elt, st)
		}
	case *ast.KeyValueExpr:
		a.evalExpr(fe, x.Key, st)
		a.evalExpr(fe, x.Value, st)
	}
}

func (a *lockAnalyzer) evalCall(fe *funcEntry, call *ast.CallExpr, st *execState, isDeferRun bool) {
	if !isDeferRun {
		for _, arg := range call.Args {
			a.evalExpr(fe, arg, st)
		}
	}
	pos := a.prog.fset.Position(call.Pos())

	// Direct call to an inline closure literal: `func() { ... }()`.
	if lit, ok := call.Fun.(*ast.FuncLit); ok {
		if litID, exists := a.byLit[lit]; exists {
			a.recordCall(fe, st, litID, pos)
			// Execute inline closure directly on st so `defer func() { release() }()`
			// releases tokens in st too!
			if litFE := a.funcs[litID]; litFE != nil && len(litFE.params) == 0 {
				a.execInlineClosure(litFE, st)
			}
		}
		return
	}

	// Call through a local variable (unlock func, local closure, or callback param).
	if id, ok := call.Fun.(*ast.Ident); ok {
		if v := identVar(fe.pkg.info, id); v != nil {
			if len(st.varTok[v]) > 0 {
				st.releaseVar(v)
				return
			}
			if fns, ok := st.varFunc[v]; ok && len(fns) > 0 {
				for _, target := range fns {
					a.recordCall(fe, st, target, pos)
					if litFE := a.funcs[target]; litFE != nil && litFE.lit != nil && len(litFE.params) == 0 {
						a.execInlineClosure(litFE, st)
					}
				}
				return
			}
			// Invoking a function-typed parameter of fe (callback).
			for idx, p := range fe.params {
				if p == v {
					a.addParamCallbackHeld(fe.id, idx, st.activeDomains())
					return
				}
			}
			return
		}
	}

	// Evaluate receiver expression if any (e.g. `e.trustGate().Preflight(...)`).
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		a.evalExpr(fe, sel.X, st)
	}

	// Direct fsutil.Flock* or lock-returning helper called as expression statement.
	if doms := a.returnedDomainsOfCall(fe.pkg.info, a.enclosingDeclName(fe), call); len(doms) > 0 {
		for _, d := range doms {
			a.recordAcquire(fe, st, d, pos)
		}
		return
	}

	// Named function, concrete method, or interface method call.
	callee := calledTypesFunc(fe.pkg.info, call.Fun)
	if callee == nil {
		return
	}
	var targets []funcID
	if id, ok := a.byTypeFunc[callee]; ok {
		targets = []funcID{id}
	} else {
		targets = a.resolveInterfaceMethod(callee)
	}
	for _, target := range targets {
		a.recordCall(fe, st, target, pos)
		// If any argument is a closure/function (or forwarded callback param)
		// passed to a parameter that target invokes while holding locks,
		// propagate those held locks across the callback seam.
		if cbParams, ok := a.paramCallbacks[target]; ok {
			for idx, cbHeld := range cbParams {
				if idx >= len(call.Args) {
					continue
				}
				combined := map[string]bool{}
				for _, d := range st.activeDomains() {
					combined[d] = true
				}
				for d := range cbHeld {
					combined[d] = true
				}
				combList := mapKeys(combined)
				// Multi-hop callback forwarding: fe passes its own param pIdx into target's callback param idx.
				if argVar := identVar(fe.pkg.info, call.Args[idx]); argVar != nil {
					for pIdx, p := range fe.params {
						if p == argVar {
							a.addParamCallbackHeld(fe.id, pIdx, combList)
						}
					}
				}
				for _, argTarget := range a.funcTargetsOfExpr(fe, st, call.Args[idx]) {
					a.recordCallWithHeld(fe, argTarget, combList, pos)
				}
			}
		}
	}
}

func (a *lockAnalyzer) execInlineClosure(litFE *funcEntry, st *execState) {
	// Used for zero-arg inline closures like `defer func() { if release != nil { release() } }()`.
	// Tracks explicit unlock releases on captured vars without mutating caller defers.
	savedDefers := st.defers
	st.defers = nil
	res := a.execStmts(litFE, litFE.body.List, []*execState{st}, nil)
	for _, s := range res {
		a.runDefers(litFE, s)
	}
	if len(res) > 0 {
		*st = *mergeStates(res)[0]
	}
	st.defers = savedDefers
}

func (a *lockAnalyzer) funcTargetsOfExpr(fe *funcEntry, st *execState, expr ast.Expr) []funcID {
	switch x := expr.(type) {
	case *ast.FuncLit:
		if id, ok := a.byLit[x]; ok {
			return []funcID{id}
		}
	case *ast.Ident:
		if v := identVar(fe.pkg.info, x); v != nil {
			return st.varFunc[v]
		}
		if fn, ok := fe.pkg.info.Uses[x].(*types.Func); ok {
			if id, exists := a.byTypeFunc[fn]; exists {
				return []funcID{id}
			}
		}
	case *ast.SelectorExpr:
		if fn := calledTypesFunc(fe.pkg.info, x); fn != nil {
			if id, exists := a.byTypeFunc[fn]; exists {
				return []funcID{id}
			}
		}
	}
	return nil
}

func (a *lockAnalyzer) enclosingDeclName(fe *funcEntry) string {
	if fe.typeFunc != nil {
		return canonicalFuncName(fe.typeFunc)
	}
	// Closures inherit the enclosing FuncDecl prefix before "$lit@".
	s := string(fe.id)
	if i := strings.Index(s, "$lit@"); i >= 0 {
		return s[:i]
	}
	return s
}

func (a *lockAnalyzer) recordAcquire(fe *funcEntry, st *execState, domain string, pos token.Position) {
	a.directAcqs[fe.id] = append(a.directAcqs[fe.id], directAcq{domain: domain, pos: pos})
	for _, outer := range st.activeDomains() {
		k := lockEdgeKey{Outer: outer, Inner: domain}
		if _, exists := a.directEdges[k]; !exists {
			a.directEdges[k] = fmt.Sprintf("%s acquires %s at %s:%d while holding %s",
				fe.display, domain, filepath.Base(pos.Filename), pos.Line, outer)
		}
	}
}

func (a *lockAnalyzer) recordCall(fe *funcEntry, st *execState, callee funcID, pos token.Position) {
	a.recordCallWithHeld(fe, callee, st.activeDomains(), pos)
}

func (a *lockAnalyzer) recordCallWithHeld(fe *funcEntry, callee funcID, outer []string, pos token.Position) {
	if a.allCalls[fe.id] == nil {
		a.allCalls[fe.id] = map[funcID]token.Position{}
	}
	if _, exists := a.allCalls[fe.id][callee]; !exists {
		a.allCalls[fe.id][callee] = pos
	}
	if len(outer) > 0 {
		a.heldCalls[fe.id] = append(a.heldCalls[fe.id], heldCall{
			callee: callee,
			outer:  outer,
			pos:    pos,
		})
	}
}

func (a *lockAnalyzer) propagateCallbacksToClosures() bool {
	changed := false
	for _, callerID := range a.sortedFuncIDs() {
		for _, hc := range a.heldCalls[callerID] {
			callee := a.funcs[hc.callee]
			if callee == nil || callee.lit == nil {
				continue
			}
			if a.litInitHeld[hc.callee] == nil {
				a.litInitHeld[hc.callee] = map[string]bool{}
			}
			for _, d := range hc.outer {
				if !a.litInitHeld[hc.callee][d] {
					a.litInitHeld[hc.callee][d] = true
					changed = true
				}
			}
		}
	}
	return changed
}

func identVar(info *types.Info, expr ast.Expr) *types.Var {
	id, ok := expr.(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	if v, ok := info.Defs[id].(*types.Var); ok {
		return v
	}
	if v, ok := info.Uses[id].(*types.Var); ok {
		return v
	}
	return nil
}

func addDomains(m map[*types.Var]map[string]bool, v *types.Var, doms []string) {
	if len(doms) == 0 {
		return
	}
	if m[v] == nil {
		m[v] = map[string]bool{}
	}
	for _, d := range doms {
		m[v][d] = true
	}
}

func mapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mergeSortedStrings(a, b []string) []string {
	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		set[s] = true
	}
	return mapKeys(set)
}

func mergeFuncIDs(a, b []funcID) []funcID {
	set := map[funcID]bool{}
	for _, x := range a {
		set[x] = true
	}
	for _, x := range b {
		set[x] = true
	}
	out := make([]funcID, 0, len(set))
	for x := range set {
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
