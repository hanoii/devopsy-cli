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

// kindGuardEdit is one change of a file's text, for kindGuardCase.
type kindGuardEdit struct{ in, at, to string }

// kindGuardCase is one way around byKind written into the package, as the cases of
// TestActivationKindsNamedInOneFile are, with any number of changes: rule the rule that must
// find it, in the file named.
type kindGuardCase struct {
	name, rule, in string
	// added is a file's text, at addedAs when it is not the bypass file beside the package's.
	added, addedAs string
	edits          []kindGuardEdit
}

// kindGuardTexts are the texts of the package's files, by their paths.
func kindGuardTexts(t *testing.T) map[string]string {
	t.Helper()
	texts := map[string]string{}
	for _, f := range sources.Go(t, true) {
		if path.Dir(f.Path) == path.Dir(kindHome) {
			texts[f.Path] = string(f.Data)
		}
	}
	return texts
}

// kindGuardFound is what the guard finds in the package of texts with c written into it.
func kindGuardFound(t *testing.T, texts map[string]string, c kindGuardCase) []kindFinding {
	t.Helper()
	texts = maps.Clone(texts)
	for _, e := range c.edits {
		if strings.Count(texts[e.in], e.at) != 1 {
			t.Fatalf("%s holds %q %d times: the change this case makes there has nowhere to go", e.in, e.at, strings.Count(texts[e.in], e.at))
		}
		texts[e.in] = strings.Replace(texts[e.in], e.at, e.to, 1)
	}
	if c.added != "" {
		texts[c.addedAs] = c.added
	}
	p := &kindPackage{fset: token.NewFileSet(), files: map[string]*ast.File{}}
	for _, name := range slices.Sorted(maps.Keys(texts)) {
		p.add(t, name, texts[name])
	}
	return p.broken()
}

const (
	kindGuardBeside = "internal/remote/activationkindbypass.go"
	kindGuardSteps  = "internal/remote/activate.go"
	// kindGuardInHead is a line of activation.head, which may ask a kind its word.
	kindGuardInHead = "\ts += activityHelpers(a.kind.word(), a.t.Path)\n"
)

// Review finding, round 2 (not fixed yet): a kind named by its constant or its number outside
// activationkind.go passes the guard where a kind's value may stand, as byKind's first argument
// and as word()'s receiver. The first guard, reading the syntax tree, failed any constant named
// outside the file; the one reading types allows any value of the kind in those two places, an
// activation's own or not. So activation.head can tell a cut rollback's mark apart by
// kindRollback.word() written into its script, the literal word of the first review's third
// finding under another name, with no answer for a release or a restore, and the guard passes
// it. Outside the file only a kind that is no constant, an activation's own, is one a site may
// hand on.
func TestActivationKindGuardTakesNoConstantOutsideItsFile(t *testing.T) {
	t.Parallel()
	texts := kindGuardTexts(t)
	method := func(result, body string) string {
		return "package remote\n\nfunc (a *activation) bypass() " + result + " { " + body + " }\n"
	}
	for _, c := range []kindGuardCase{
		{name: "a constant's word written where a mark's kind is told apart", in: kindGuardSteps, edits: []kindGuardEdit{{kindGuardSteps, kindGuardInHead,
			kindGuardInHead + "\ts += \"[ \\\"$ra_kind\\\" != \" + kindRollback.word() + \" ] || cut_from=\\n\"\n"}}},
		{name: "a constant handed to byKind", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: method("string", `return byKind(kindRestore, forRelease("a release's"), forRollback("a rollback's"), forRestore("a restore's"))`)},
		{name: "a number handed to byKind", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: method("string", `return byKind(3, forRelease("a release's"), forRollback("a rollback's"), forRestore("a restore's"))`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			found := kindGuardFound(t, texts, c)
			if !slices.ContainsFunc(found, func(f kindFinding) bool { return f.pos.Filename == c.in }) {
				t.Errorf("the guard passes a kind named outside %s, in %s; it found: %v", kindHome, c.in, found)
			}
		})
	}
}

// Rules of the guard that no case of TestActivationKindsNamedInOneFile proves: with each one
// taken out of kindPackage.broken, its thirty-one cases all still pass. They hold today, and
// these are the cases that fail without them:
//
//   - a kind read through an import's generic has no type the guard can read, since the imports
//     are left empty, and the line that says so is the only thing between such a site and a
//     silent pass;
//   - a kind added to the constants and to activationKinds with no answer in byKind is found by
//     byKind's count of answers and its cases alone, where "a kind added with no answer" is
//     found by the list it left the kind out of;
//   - a kind handed to another function in byKind's place, as its first argument;
//   - a method value of word, and a second type holding a kind;
//   - byKind answering as a release in place of its panic;
//   - the package's own tests, read as its other files are.
func TestActivationKindGuardRulesNoCaseProved(t *testing.T) {
	t.Parallel()
	texts := kindGuardTexts(t)
	method := func(result, body string) string {
		return "package remote\n\nfunc (a *activation) bypass() " + result + " { " + body + " }\n"
	}
	for _, c := range []kindGuardCase{
		{name: "read through an import's generic", rule: "value", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: "package remote\n\nimport \"cmp\"\n\nfunc bypass(a, b *activation) bool { return cmp.Or(a, b).kind == 2 }\n"},
		{name: "ranged through an import's generic", rule: "value", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: "package remote\n\nimport \"slices\"\n\nfunc bypass(as []*activation) bool {\n\tfor _, b := range slices.Clone(as) {\n\t\tif b.kind == 2 {\n\t\t\treturn true\n\t\t}\n\t}\n\treturn false\n}\n"},
		{name: "a kind added to the constants and the list, with no answer", rule: "byKind", in: kindHome, edits: []kindGuardEdit{
			{kindHome, "\tkindRestore\n)", "\tkindRestore\n\tkindRehearsal\n)"},
			{kindHome, "{kindRelease, kindRollback, kindRestore}", "{kindRelease, kindRollback, kindRestore, kindRehearsal}"}}},
		{name: "a kind added, answered as a restore in byKind's switch", rule: "byKind", in: kindHome, edits: []kindGuardEdit{
			{kindHome, "\tkindRestore\n)", "\tkindRestore\n\tkindRehearsal\n)"},
			{kindHome, "{kindRelease, kindRollback, kindRestore}", "{kindRelease, kindRollback, kindRestore, kindRehearsal}"},
			{kindHome, "\tcase kindRestore:\n\t\treturn restore.v\n", "\tcase kindRestore, kindRehearsal:\n\t\treturn restore.v\n"}}},
		{name: "handed to a function as its first argument", rule: "value", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: "package remote\n\nfunc restored(k any) bool { return k == any(3) }\n\nfunc (a *activation) bypass() bool { return restored(a.kind) }\n"},
		{name: "its word as a method value", rule: "value", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: method("bool", "w := a.kind.word\nreturn w() == \"restore\"")},
		{name: "held by another type", rule: "type", in: kindGuardBeside, addedAs: kindGuardBeside,
			added: "package remote\n\ntype other struct{ kind activationKind }\n"},
		{name: "byKind answering as a release in place of its panic", rule: "byKind", in: kindHome, edits: []kindGuardEdit{
			{kindHome, "\tpanic(\"remote.byKind: no activation kind \" + strconv.Itoa(int(k)))\n", "\treturn release.v\n"}}},
		{name: "in a test of the package", rule: "value", in: "internal/remote/activationkindbypass_test.go", addedAs: "internal/remote/activationkindbypass_test.go",
			added: "package remote\n\nfunc restoreFor(a *activation) bool { return a.kind == 3 }\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			found := kindGuardFound(t, texts, c)
			if !slices.ContainsFunc(found, func(f kindFinding) bool { return f.rule == c.rule && f.pos.Filename == c.in }) {
				t.Errorf("the guard's %q rule passes this in %s; it found: %v", c.rule, c.in, found)
			}
		})
	}
}
