package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// observationCalls are the references that read a pane or judge what it
// shows, called or taken as a value: any .ProgramStatus or .CaptureVT (a
// terminal's status and screen), and Evaluate or PlainText of
// internal/detect under whatever name the file imports it (the screen
// decoder); a dot import of internal/detect counts as one.
func observationCalls(fset *token.FileSet, f *ast.File) []token.Position {
	const detectPath = "github.com/est7/rex-amq-adapter/internal/detect"
	var hits []token.Position
	names := map[string]bool{}
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) != detectPath {
			continue
		}
		switch {
		case imp.Name == nil:
			names["detect"] = true
		case imp.Name.Name == ".":
			hits = append(hits, fset.Position(imp.Pos()))
		default:
			names[imp.Name.Name] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "ProgramStatus", "CaptureVT":
			hits = append(hits, fset.Position(sel.Sel.Pos()))
		case "Evaluate", "PlainText":
			if pkg, ok := sel.X.(*ast.Ident); ok && names[pkg.Name] {
				hits = append(hits, fset.Position(sel.Sel.Pos()))
			}
		}
		return true
	})
	return hits
}

// Only internal/app/activity.go, the observation adapter, may read a pane's
// status or screen or decode a screen in production code across cmd/ and
// internal/ (internal/rex defines the client calls, internal/detect the
// decoder): every readiness, health, blocked, close, observe, watchdog,
// inject, revive and startup look goes through it.
func TestObservationConfinedToTheAdapter(t *testing.T) {
	// Prove the guard catches each planted violation first.
	fset := token.NewFileSet()
	planted, err := parser.ParseFile(fset, "planted.go", `package app
import (
	"github.com/est7/rex-amq-adapter/internal/detect"
	detector "github.com/est7/rex-amq-adapter/internal/detect"
)
func bad(t Terminal) {
	_, _, _ = t.ProgramStatus(nil, "b")
	_, _ = t.CaptureVT(nil, "b")
	capture := t.CaptureVT
	_, _ = capture(nil, "b")
	_, _ = detect.Evaluate("claude", detect.Input{})
	_ = detect.PlainText("")
	_, _ = detector.Evaluate("claude", detector.Input{})
	_ = other.Evaluate()
}
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if hits := observationCalls(fset, planted); len(hits) != 6 {
		t.Fatalf("planted violations: found %d hits, want 6", len(hits))
	}
	dot, err := parser.ParseFile(fset, "dot.go", `package app
import . "github.com/est7/rex-amq-adapter/internal/detect"
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if hits := observationCalls(fset, dot); len(hits) != 1 {
		t.Fatalf("a dot import of detect: found %d hits, want 1", len(hits))
	}

	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(repo, "internal", "app", "activity.go")
	exempt := []string{filepath.Join(repo, "internal", "rex") + string(filepath.Separator), filepath.Join(repo, "internal", "detect") + string(filepath.Separator)}
	adapterCalls := 0
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(repo, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			for _, x := range exempt {
				if strings.HasPrefix(path, x) {
					return nil
				}
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			hits := observationCalls(fset, f)
			if path == allowed {
				adapterCalls += len(hits)
				return nil
			}
			for _, pos := range hits {
				t.Errorf("%s: reads a pane or decodes a screen outside internal/app/activity.go; route through the observation adapter", pos)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if adapterCalls < 4 {
		t.Fatalf("internal/app/activity.go has %d observation calls; the guard may not be matching", adapterCalls)
	}
}
