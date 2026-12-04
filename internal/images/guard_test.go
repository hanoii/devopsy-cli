package images

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// No error of Docker's (a method of Docker, called on a Set's Docker or on a value declared as a
// Docker) is dropped: each is returned, wrapped, said, or passed to Set.probed, which passes on
// what a held devopsy said in it (report.Logger.GoesOn) for a caller that goes on past it. An
// error left out (`_`, a call as a statement) or only compared (with nil, or by errors.Is) is
// dropped, and with it a door's error line, a code for the admin among it. Read on the syntax
// tree, each error by its variable's uses in its file.
func TestDockerErrorsNeverDropped(t *testing.T) {
	t.Parallel()
	methods := map[string]bool{}
	dt := reflect.TypeFor[Docker]()
	for i := range dt.NumMethod() {
		methods[dt.Method(i).Name] = true
	}
	for _, f := range sources.Go(t, false) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.Path, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		parents := map[ast.Node]ast.Node{}
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if len(stack) > 0 {
				parents[n] = stack[len(stack)-1]
			}
			stack = append(stack, n)
			return true
		})
		// uses are the identifiers of obj in the file but its declaration's.
		uses := func(obj *ast.Object, decl *ast.Ident) []*ast.Ident {
			var out []*ast.Ident
			ast.Inspect(file, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id != decl && id.Obj == obj {
					out = append(out, id)
				}
				return true
			})
			return out
		}
		// compared says whether id, an error, is only compared where it stands: with nil, or as
		// errors.Is' first argument.
		compared := func(id *ast.Ident) bool {
			switch p := parents[id].(type) {
			case *ast.BinaryExpr:
				other := p.X
				if other == ast.Expr(id) {
					other = p.Y
				}
				o, ok := other.(*ast.Ident)
				return (p.Op == token.EQL || p.Op == token.NEQ) && ok && o.Name == "nil"
			case *ast.CallExpr:
				s, ok := p.Fun.(*ast.SelectorExpr)
				if !ok || len(p.Args) == 0 || p.Args[0] != ast.Expr(id) {
					return false
				}
				pkg, ok := s.X.(*ast.Ident)
				return ok && pkg.Name == "errors" && s.Sel.Name == "Is"
			}
			return false
		}
		ast.Inspect(file, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok || !methods[sel.Sel.Name] || !isDocker(sel.X) {
				return true
			}
			dropped := false
			switch p := parents[c].(type) {
			case *ast.ExprStmt:
				dropped = true
			case *ast.AssignStmt:
				id, ok := p.Lhs[len(p.Lhs)-1].(*ast.Ident)
				switch {
				case !ok:
				case id.Name == "_":
					dropped = true
				case id.Obj != nil:
					dropped = true
					for _, u := range uses(id.Obj, id) {
						if !compared(u) {
							dropped = false
						}
					}
				}
			}
			if dropped {
				t.Errorf("%s: an error of Docker's %s dropped: return it, say it, or pass it to Set.probed", fset.Position(c.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
}

// isDocker says whether x is a Docker: a field named Docker (a Set's), or an identifier declared
// with Docker's type (a parameter, a variable).
func isDocker(x ast.Expr) bool {
	switch v := x.(type) {
	case *ast.SelectorExpr:
		return v.Sel.Name == "Docker"
	case *ast.Ident:
		if v.Obj == nil {
			return false
		}
		var typ ast.Expr
		switch d := v.Obj.Decl.(type) {
		case *ast.Field:
			typ = d.Type
		case *ast.ValueSpec:
			typ = d.Type
		}
		switch tv := typ.(type) {
		case *ast.Ident:
			return tv.Name == "Docker"
		case *ast.SelectorExpr:
			return tv.Sel.Name == "Docker"
		}
	}
	return false
}
