package remote

import (
	"go/ast"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// Review round 2 (Opus): two ways past TestActivationKindsNamedInOneFile's rules that compile
// and tell a kind apart outside byKind.
//
//   - Bug: the word rule checks only the call's parent, so a writer (head) may join the word to
//     a string and compare the sum: "" + a.kind.word() == "restore" passes, a "+" being one of
//     the shapes a writer is allowed.
//   - Bug: the value rule lets a kind stand as any composite literal's "kind" key in kindHome,
//     not only an activation's (a constructor's kind), so a predicate there may box the kind in
//     a struct of its own and compare it: struct{ kind any }{kind: a.kind} == the same with
//     kindRestore passes.
func TestActivationKindGuardRound2Bypasses(t *testing.T) {
	t.Parallel()
	real := &kindPackage{fset: token.NewFileSet(), files: map[string]*ast.File{}}
	texts := map[string]string{}
	for _, f := range sources.Go(t, true) {
		if path.Dir(f.Path) != path.Dir(kindHome) {
			continue
		}
		real.add(t, f.Path, string(f.Data))
		texts[f.Path] = string(f.Data)
	}
	written := "\ts += activityHelpers(a.kind.word(), a.t.Path)\n"
	for _, c := range []struct{ name, rule, in, at, to string }{
		{name: "its word joined, then compared", rule: "word", in: "internal/remote/activate.go",
			at: written, to: written + "\tif \"\"+a.kind.word() == \"restore\" {\n\t\ts += \"\"\n\t}\n"},
		{name: "a kind boxed in a struct of its own in the home file", rule: "value", in: kindHome,
			at: "\n// word is", to: "\nfunc restored(a *activation) bool {\n\tb := struct{ kind any }{kind: a.kind}\n\treturn b == struct{ kind any }{kind: kindRestore}\n}\n\n// word is"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if strings.Count(texts[c.in], c.at) != 1 {
				t.Fatalf("%s holds %q %d times", c.in, c.at, strings.Count(texts[c.in], c.at))
			}
			p := &kindPackage{fset: real.fset, files: maps.Clone(real.files)}
			p.add(t, c.in, strings.Replace(texts[c.in], c.at, c.to, 1))
			found := p.broken()
			if !slices.ContainsFunc(found, func(f kindFinding) bool { return f.rule == c.rule && f.pos.Filename == c.in }) {
				t.Errorf("the guard's %q rule passes this in %s:\n%s\nit found: %v", c.rule, c.in, c.to, found)
			}
		})
	}
}
