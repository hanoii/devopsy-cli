package remote

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// An activation whose kind was never set answers for none: the kinds start past the zero
// value, so byKind panics on it as on any value that is no kind, where a kind at zero would
// give every such activation a release's answers without a word.
func TestActivationWithoutAKindAnswersForNone(t *testing.T) {
	t.Parallel()
	var a activation
	defer func() {
		if recover() == nil {
			t.Errorf("an activation with no kind set answers as a %q", a.kind.word())
		}
	}()
	_ = a.kind.word()
}

// An activation's kind is named in activationkind.go alone, and byKind there takes one answer
// for each kind and gives each kind its own: every other site of the package then answers for
// every kind or does not compile, and a kind added without its answer in byKind fails here,
// before any site could leave it out. A site testing a kind another way (a comparison, a
// switch) names its constant, and fails here too. activationKinds lists every kind once: a
// reader of a mark's word goes through them all. Read on the syntax tree.
func TestActivationKindsNamedInOneFile(t *testing.T) {
	t.Parallel()
	const home = "internal/remote/activationkind.go"
	fset := token.NewFileSet()
	var kinds, listed []string
	var by *ast.FuncDecl
	files := map[string]*ast.File{}
	for _, f := range sources.Go(t, true) {
		if !strings.HasPrefix(f.Path, "internal/remote/") {
			continue
		}
		file, err := parser.ParseFile(fset, f.Path, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[f.Path] = file
	}
	if files[home] == nil {
		t.Fatalf("no %s", home)
	}
	for _, d := range files[home].Decls {
		switch d := d.(type) {
		case *ast.GenDecl:
			// The constants of the type: the block's first names it, the others follow by iota.
			typed := false
			for _, spec := range d.Specs {
				v, ok := spec.(*ast.ValueSpec)
				if ok && d.Tok == token.VAR && len(v.Names) == 1 && v.Names[0].Name == "activationKinds" && len(v.Values) == 1 {
					if lit, ok := v.Values[0].(*ast.CompositeLit); ok {
						for _, e := range lit.Elts {
							if id, ok := e.(*ast.Ident); ok {
								listed = append(listed, id.Name)
							}
						}
					}
				}
				if !ok || d.Tok != token.CONST {
					continue
				}
				if id, ok := v.Type.(*ast.Ident); ok {
					typed = id.Name == "activationKind"
				} else if v.Type != nil || v.Values != nil {
					typed = false
				}
				if typed {
					for _, n := range v.Names {
						kinds = append(kinds, n.Name)
					}
				}
			}
		case *ast.FuncDecl:
			if d.Name.Name == "byKind" && d.Recv == nil {
				by = d
			}
		}
	}
	if len(kinds) < 3 || by == nil {
		t.Fatalf("%s: the kinds %v, byKind %v", home, kinds, by != nil)
	}
	if !slices.Equal(listed, kinds) {
		t.Errorf("activationKinds lists %v, the kinds are %v: a kind left out is one no reader of a mark's word knows", listed, kinds)
	}

	// byKind: the kind, then one answer a kind, and a case a kind returning that kind's answer.
	var answers []string
	for _, p := range by.Type.Params.List[1:] {
		for _, n := range p.Names {
			answers = append(answers, n.Name)
		}
	}
	if len(answers) != len(kinds) {
		t.Errorf("byKind takes %d answers (%v) for %d kinds (%v): a kind needs an answer of its own type there, and every site then answers for it or does not compile", len(answers), answers, len(kinds), kinds)
	}
	cased, returned := map[string]bool{}, map[string]bool{}
	ast.Inspect(by.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		var names []string
		for _, e := range c.List {
			if id, ok := e.(*ast.Ident); ok {
				names = append(names, id.Name)
			}
		}
		var answer string
		if len(c.Body) == 1 {
			if r, ok := c.Body[0].(*ast.ReturnStmt); ok && len(r.Results) == 1 {
				if sel, ok := r.Results[0].(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok {
						answer = id.Name
					}
				}
			}
		}
		// Its own by its name: kindRelease returns release's.
		if len(names) != 1 || !slices.Contains(answers, answer) || returned[answer] || !strings.EqualFold(names[0], "kind"+answer) {
			t.Errorf("byKind's case %v returns %q: each case is one kind returning its own answer (of %v), named after it", names, answer, answers)
			return true
		}
		cased[names[0]], returned[answer] = true, true
		return true
	})
	for _, k := range kinds {
		if !cased[k] {
			t.Errorf("byKind has no case for %s: a kind with no case there has no answer anywhere", k)
		}
	}

	// No other file names a kind: it answers through byKind, for every kind.
	for path, file := range files {
		if path == home {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && slices.Contains(kinds, id.Name) {
				t.Errorf("%s names %s: a site that differs by kind answers for every kind through byKind (forRelease, forRollback, forRestore), never by naming one", fset.Position(id.Pos()), id.Name)
			}
			return true
		})
	}
}
