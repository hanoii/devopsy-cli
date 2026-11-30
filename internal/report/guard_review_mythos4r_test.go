package report

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// Review mythos4r, a gap in TestErrorsSaidWhole's reach: it reads a Failure's Msg and Details
// and never a cli.ExitError's Msg, the other message a command exits with. 875c1a5 turned six
// of those into Err (--shell, --context-hash, --missing-vars, the uids, a project's load), and
// with them put back the guard passes; these still hold an error's text, by %v, so whatever
// their error carries (details, fixes, said lines, a code) stops there. One more builds its
// text in a variable first (the env capability's failure, internal/cli/capabilities.go), which
// no reading of the syntax finds.
func TestReviewMythos4rExitErrorMsgHoldsNoErrorText(t *testing.T) {
	t.Parallel()
	errName := regexp.MustCompile(`^([a-z]*[eE]rr|err[A-Z]\w*)$`)
	verb := regexp.MustCompile(`%[-+# 0-9.*]*[a-zA-Z%]`)
	// holdsText: n holds an error's text, an .Error() call or a fmt.Sprintf giving %v or %s
	// to an argument named as an error.
	holdsText := func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(m ast.Node) bool {
			c, ok := m.(*ast.CallExpr)
			if !ok {
				return !found
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				return !found
			}
			if sel.Sel.Name == "Error" && len(c.Args) == 0 {
				found = true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "fmt" && sel.Sel.Name == "Sprintf" && len(c.Args) > 1 {
				if lit, ok := c.Args[0].(*ast.BasicLit); ok {
					format, _ := strconv.Unquote(lit.Value)
					var verbs []string
					for _, v := range verb.FindAllString(format, -1) {
						if v != "%%" {
							verbs = append(verbs, v[len(v)-1:])
						}
					}
					for i, a := range c.Args[1:] {
						if id, ok := a.(*ast.Ident); ok && i < len(verbs) && (verbs[i] == "v" || verbs[i] == "s") && errName.MatchString(id.Name) {
							found = true
						}
					}
				}
			}
			return !found
		})
		return found
	}
	for _, f := range sources.Go(t, false) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.Path, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			typ := ""
			switch t := lit.Type.(type) {
			case *ast.Ident:
				typ = t.Name
			case *ast.SelectorExpr:
				typ = t.Sel.Name
			}
			if typ != "ExitError" {
				return true
			}
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Msg" && holdsText(kv.Value) {
						text := string(f.Data[fset.Position(kv.Pos()).Offset:fset.Position(kv.End()).Offset])
						t.Errorf("%s:%d makes an error's text alone into an ExitError's words: %s", f.Path, fset.Position(kv.Pos()).Line, strings.Join(strings.Fields(text), " "))
					}
				}
			}
			return true
		})
	}
}
