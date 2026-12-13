package remote

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path"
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
	// byKind's panic is the pass: the line below is reached only with an answer.
	defer func() { _ = recover() }()
	t.Errorf("an activation with no kind set answers as %s", byKind(a.kind, forRelease("a release"), forRollback("a rollback"), forRestore("a restore")))
}

// kindHome is the one file that tells an activation's kinds apart.
const kindHome = "internal/remote/activationkind.go"

// kindWordWriters are the functions outside kindHome that ask a kind its word, each to write it
// into its script (the activity's kind, the activating mark's), and kindWordReaders those in
// kindHome that compare it, to a word read from a mark.
var (
	kindWordWriters = []string{"head", "goLive"}
	kindWordReaders = []string{"kindWords", "byKindWord"}
)

// kindEdit is one change of the text of one of the package's files.
type kindEdit struct{ in, at, to string }

// kindBypass is one way around byKind written into the package, which the guard must find:
// by the rule named, in the file added or, with none added, in the first one changed.
type kindBypass struct {
	name, rule string
	// added is a file beside the package's, at as when it is not kindBeside.
	added, as string
	edits     []kindEdit
}

const (
	kindBeside = "internal/remote/activationkindbypass.go"
	kindSteps  = "internal/remote/activate.go"
	// kindInHead is a line of activation.head, which may ask a kind its word.
	kindInHead = "\ts += activityHelpers(a.kind.word(), a.t.Path)\n"
)

// An activation's kind is told apart in activationkind.go alone. Every other site hands an
// activation's kind to byKind, which takes one answer for each kind, each of its own type, and
// gives each kind its own: such a site answers for every kind or does not compile, and a kind
// added without its answer in byKind fails here, before any site could leave it out. No site
// reaches a kind another way: by its constant, its number, a conversion, a comparison, a switch,
// a variable, its word compared, a predicate of its own, or an answer built around forRelease,
// forRollback and forRestore. Read on the package's types, and proved on each of those ways
// written into the package, which must each fail the rule that names it: a rule no case fails
// could be taken out with nothing noticing.
//
// Its limit: a kind's word is a string once a writer handed it to one of the package's
// functions or joined it into its script, and what is done with that string is not followed
// (for example Quote(a.kind.word()) == "restore").
func TestActivationKindsNamedInOneFile(t *testing.T) {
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
	if texts[kindHome] == "" {
		t.Fatalf("no %s", kindHome)
	}
	for _, f := range real.broken() {
		t.Error(f)
	}

	// method is a file beside the package's with a method of activation, and file one with decls.
	file := func(decls string) string { return "package remote\n\n" + decls + "\n" }
	method := func(result, body string) string {
		return file("func (a *activation) bypass() " + result + " { " + body + " }")
	}
	// inHome is a declaration added to kindHome, inHead code added to activation.head, where a
	// kind's word may be asked, and added a kind added to the constants and to the list.
	inHome := func(decl string) []kindEdit {
		return []kindEdit{{kindHome, "\n// word is", "\n" + decl + "\n\n// word is"}}
	}
	inHead := func(code string) []kindEdit { return []kindEdit{{kindSteps, kindInHead, kindInHead + code}} }
	added := []kindEdit{
		{kindHome, "\tkindRestore\n)", "\tkindRestore\n\tkindRehearsal\n)"},
		{kindHome, "{kindRelease, kindRollback, kindRestore}", "{kindRelease, kindRollback, kindRestore, kindRehearsal}"},
	}
	const answers = `forRelease("a release's"), forRollback("a rollback's"), forRestore("a restore's")`
	for _, c := range []kindBypass{
		// A kind's value, outside the file that makes the kinds.
		{name: "compared to a number", rule: "value", added: method("bool", "return a.kind == 2")},
		{name: "ordered", rule: "value", added: method("bool", "return a.kind > 0")},
		{name: "switched on", rule: "value", added: method("bool", "switch a.kind {\ncase 0:\nreturn true\n}\nreturn false")},
		{name: "compared to a conversion", rule: "type", added: method("bool", "return a.kind == activationKind(1)")},
		{name: "compared to a listed kind", rule: "list", added: method("bool", "return a.kind != activationKinds[0]")},
		{name: "kept in a variable", rule: "value", added: method("any", "k := a.kind\nreturn k")},
		{name: "handed to a function", rule: "value", added: method("int", "return len(make([]int, a.kind))")},
		{name: "handed to a function as its first argument", rule: "value",
			added: file("func restored(k any) bool { return k == any(3) }\n\nfunc (a *activation) bypass() bool { return restored(a.kind) }")},
		{name: "set by a number", rule: "value", added: method("", "a.kind = 2")},
		{name: "built with a number", rule: "value", added: file("func bypass() *activation { return &activation{kind: 2} }")},
		{name: "built with a constant", rule: "value", added: file("func bypass() *activation { return &activation{kind: kindRestore} }")},
		{name: "held by another type", rule: "type", added: file("type other struct{ kind activationKind }")},
		{name: "in a test of the package", rule: "value", as: "internal/remote/activationkindbypass_test.go",
			added: file("func restoreFor(a *activation) bool { return a.kind == 3 }")},
		// A constant of the kind is no activation's own: handed to byKind or asked its word, it
		// is a kind named, whose answer or word stands for one kind with none for the others.
		{name: "a constant handed to byKind", rule: "value", added: method("string", "return byKind(kindRestore, "+answers+")")},
		{name: "a number handed to byKind", rule: "value", added: method("string", "return byKind(3, "+answers+")")},
		{name: "a constant's word written where a mark's kind is told apart", rule: "value",
			edits: inHead("\ts += \"[ \\\"$ra_kind\\\" != \" + kindRollback.word() + \" ] || cut_from=\\n\"\n")},
		{name: "a constant handed to byKind in the home file", rule: "value",
			edits: inHome("func restoreOnly() string { return byKind(kindRestore, " + answers + ") }")},
		// A kind whose type the guard cannot read, the imports being left empty, is no pass.
		{name: "read through an import's generic", rule: "value",
			added: file("import \"cmp\"\n\nfunc bypass(a, b *activation) bool { return cmp.Or(a, b).kind == 2 }")},
		{name: "ranged through an import's generic", rule: "value",
			added: file("import \"slices\"\n\nfunc bypass(as []*activation) bool {\n\tfor _, b := range slices.Clone(as) {\n\t\tif b.kind == 2 {\n\t\t\treturn true\n\t\t}\n\t}\n\treturn false\n}")},
		// A kind's word, anywhere but written into a script by its writers.
		{name: "its word compared to a literal", rule: "word", added: method("bool", `return a.kind.word() == "restore"`)},
		{name: "its word compared to the activity's", rule: "word",
			added: file("import \"github.com/hanoii/devopsy-cli/internal/activity\"\n\nfunc (a *activation) bypass() bool { return a.kind.word() == activity.KindRestore }")},
		{name: "its word kept", rule: "word", added: method("bool", "w := a.kind.word()\nreturn w == \"restore\"")},
		{name: "its word as a method value", rule: "value", added: method("bool", "w := a.kind.word\nreturn w() == \"restore\"")},
		{name: "its word written by another function", rule: "word", added: method("string", "s := \"\"\ns += \"kind \" + a.kind.word()\nreturn s")},
		{name: "its word written by another type's function", rule: "word",
			added: file("type other struct{ a *activation }\n\nfunc (o other) head() string {\n\ts := \"\"\n\ts += \"kind \" + o.a.kind.word()\n\treturn s\n}")},
		{name: "its word returned where it is written", rule: "word", edits: inHead("\tif a.t == nil {\n\t\treturn \"kind \" + a.kind.word()\n\t}\n")},
		{name: "its word compared where it is written", rule: "word", edits: inHead("\tif a.kind.word() == \"restore\" {\n\t\ts += \"\"\n\t}\n")},
		{name: "its word tested where it is written", rule: "word", edits: inHead("\tif strings.HasPrefix(a.kind.word(), \"re\") {\n\t\ts += \"\"\n\t}\n")},
		// A sum is no script until it is written: the rule reads what the whole sum is for.
		{name: "its word joined, then compared", rule: "word", edits: inHead("\tif \"\"+a.kind.word() == \"restore\" {\n\t\ts += \"\"\n\t}\n")},
		{name: "its word joined in parentheses, then compared", rule: "word", edits: inHead("\tif (a.kind.word() + \"\") == \"restore\" {\n\t\ts += \"\"\n\t}\n")},
		{name: "its word joined, then switched on", rule: "word", edits: inHead("\tswitch a.kind.word() + \"\" {\n\tcase \"restore\":\n\t\ts += \"\"\n\t}\n")},
		{name: "its word joined, then measured", rule: "word", edits: inHead("\tif len(a.kind.word()+\"\") == 7 {\n\t\ts += \"\"\n\t}\n")},
		{name: "its word joined, then kept", rule: "word", edits: inHead("\tw := \"\" + a.kind.word()\n\tif w == \"restore\" {\n\t\ts += \"\"\n\t}\n")},
		// The file that makes the kinds tells them apart in byKind alone.
		{name: "a method of the kind, called", rule: "value", added: method("bool", "return a.kind.restored()"),
			edits: inHome("func (k activationKind) restored() bool { return k != kindRelease }")},
		{name: "a method of the kind by a constant", rule: "value", edits: inHome("func (k activationKind) restored() bool { return k != kindRelease }")},
		{name: "a method of the kind by a number", rule: "value", edits: inHome("func (k activationKind) restored() bool { return k > 1 }")},
		{name: "a function of the kind's word", rule: "word", edits: inHome("func restored(a *activation) bool { return a.kind.word() == \"restore\" }")},
		// A kind under a kind key is a constructor's alone: of an activation, by a constant.
		{name: "a kind boxed in a struct of its own in the home file", rule: "value",
			edits: inHome("func restored(a *activation) bool {\n\tb := struct{ kind any }{kind: a.kind}\n\treturn b == struct{ kind any }{kind: kindRestore}\n}")},
		{name: "a constant boxed in a struct of its own in the home file", rule: "value",
			edits: inHome("func third() any { return struct{ kind any }{kind: kindRestore} }")},
		{name: "a constant's word kept in the home file", rule: "value", edits: inHome("var restoreWord = kindRestore.word()")},
		{name: "a kind under a map's key in the home file", rule: "value",
			edits: inHome("func restored(a *activation) bool {\n\tkind := \"kind\"\n\treturn map[string]any{kind: a.kind}[kind] == any(kindRestore)\n}")},
		{name: "an activation built with a number in the home file", rule: "value", edits: inHome("func third() *activation { return &activation{kind: 3} }")},
		{name: "an activation built with another's kind in the home file", rule: "value",
			edits: inHome("func alike(a *activation) *activation { return &activation{kind: a.kind} }")},
		// Every package-level value of the type is a constant of the file, listed and answered.
		{name: "a kind converted among the constants", rule: "kinds",
			edits: []kindEdit{{kindHome, "\tkindRestore\n)", "\tkindRestore\n\tkindSync = activationKind(4)\n)"}}},
		{name: "a kind converted beside the constants", rule: "kinds", edits: inHome("const kindRehearsal = activationKind(4)")},
		{name: "a kind added, left out of the list", rule: "kinds", edits: added[:1]},
		{name: "a kind declared in another file", rule: "kinds", added: file("const kindExtra activationKind = 3")},
		{name: "a kind in a variable", rule: "kinds", edits: inHome("var kindLast = kindRestore")},
		{name: "a kind left out of the list", rule: "kinds",
			edits: []kindEdit{{kindHome, "{kindRelease, kindRollback, kindRestore}", "{kindRelease, kindRollback}"}}},
		// byKind: one answer and one case a kind, each kind its own, then a panic.
		{name: "a kind added to the constants and the list, with no answer", rule: "byKind", edits: added},
		{name: "a kind added, answered as a restore in byKind's switch", rule: "byKind",
			edits: append(slices.Clone(added), kindEdit{kindHome, "\tcase kindRestore:\n\t\treturn restore.v\n", "\tcase kindRestore, kindRehearsal:\n\t\treturn restore.v\n"})},
		{name: "byKind's cases swapped", rule: "byKind", edits: []kindEdit{{kindHome,
			"\tcase kindRollback:\n\t\treturn rollback.v\n\tcase kindRestore:\n\t\treturn restore.v\n", "\tcase kindRollback:\n\t\treturn restore.v\n\tcase kindRestore:\n\t\treturn rollback.v\n"}}},
		{name: "byKind's kinds swapped", rule: "byKind", edits: []kindEdit{{kindHome,
			"\tcase kindRollback:\n\t\treturn rollback.v\n\tcase kindRestore:\n\t\treturn restore.v\n", "\tcase kindRestore:\n\t\treturn rollback.v\n\tcase kindRollback:\n\t\treturn restore.v\n"}}},
		{name: "byKind's answers' types swapped", rule: "byKind", edits: []kindEdit{{kindHome,
			"release releaseAnswer[T], rollback rollbackAnswer[T], restore restoreAnswer[T]) T {", "release releaseAnswer[T], rollback restoreAnswer[T], restore rollbackAnswer[T]) T {"}}},
		{name: "byKind's last case a default", rule: "byKind",
			edits: []kindEdit{{kindHome, "\tcase kindRestore:\n\t\treturn restore.v\n", "\tdefault:\n\t\treturn restore.v\n"}}},
		{name: "a default added to byKind", rule: "byKind",
			edits: []kindEdit{{kindHome, "\tcase kindRestore:\n\t\treturn restore.v\n", "\tcase kindRestore:\n\t\treturn restore.v\n\tdefault:\n\t\treturn release.v\n"}}},
		{name: "byKind switching on a constant", rule: "byKind", edits: []kindEdit{{kindHome, "\tswitch k {\n", "\tswitch kindRestore {\n"}}},
		{name: "a test of the kind in byKind", rule: "byKind",
			edits: []kindEdit{{kindHome, "\tswitch k {\n", "\tif k == kindRestore {\n\t\treturn rollback.v\n\t}\n\tswitch k {\n"}}},
		{name: "byKind answering as a release in place of its panic", rule: "byKind",
			edits: []kindEdit{{kindHome, "\tpanic(\"remote.byKind: no activation kind \" + strconv.Itoa(int(k)))\n", "\treturn release.v\n"}}},
		// An answer is made by its own constructor alone.
		{name: "answers built around their types", rule: "answer",
			added: method("string", `return byKind(a.kind, forRelease("x"), rollbackAnswer[string](forRelease("x")), restoreAnswer[string]{})`)},
		{name: "answers built around their types in the home file", rule: "answer",
			edits: inHome("func alike[T any](v T) rollbackAnswer[T] { return rollbackAnswer[T](forRelease(v)) }")},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := &kindPackage{fset: real.fset, files: maps.Clone(real.files)}
			changed := maps.Clone(texts)
			in := ""
			for _, e := range c.edits {
				if strings.Count(changed[e.in], e.at) != 1 {
					t.Fatalf("%s holds %q %d times: the change this case makes there has nowhere to go", e.in, e.at, strings.Count(changed[e.in], e.at))
				}
				changed[e.in] = strings.Replace(changed[e.in], e.at, e.to, 1)
				p.add(t, e.in, changed[e.in])
				in = cmp.Or(in, e.in)
			}
			if c.added != "" {
				in = cmp.Or(c.as, kindBeside)
				p.add(t, in, c.added)
			}
			found := p.broken()
			if !slices.ContainsFunc(found, func(f kindFinding) bool { return f.rule == c.rule && f.pos.Filename == in }) {
				t.Errorf("the guard's %q rule passes this in %s:\n%s%v\nit found: %v", c.rule, in, c.added, c.edits, found)
			}
		})
	}
}

// kindPackage is the package's files, parsed, for kindPackage.broken.
type kindPackage struct {
	fset  *token.FileSet
	files map[string]*ast.File
}

// add parses src as the package's file at name, in place of the one there.
func (p *kindPackage) add(t *testing.T, name, src string) {
	t.Helper()
	file, err := parser.ParseFile(p.fset, name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	p.files[name] = file
}

// kindFinding is one place that breaks a rule of kindPackage.broken.
type kindFinding struct {
	rule string
	pos  token.Position
	msg  string
}

func (f kindFinding) String() string { return f.pos.String() + ": " + f.msg }

// kindImports gives every import an empty package: the rules read the package's own types
// alone, so its imports are never loaded, and what they would have typed is left untyped.
type kindImports map[string]*types.Package

func (i kindImports) Import(p string) (*types.Package, error) {
	if i[p] == nil {
		i[p] = types.NewPackage(p, path.Base(p))
	}
	return i[p], nil
}

// broken is where the package breaks the rules that keep an activation's kind told apart in
// kindHome alone, each finding under its rule's name:
//
//   - kinds: every package-level value of activationKind is a constant of kindHome, listed in
//     activationKinds in order.
//   - byKind: byKind takes the kind and one answer for each kind, and is a switch on the kind,
//     one case a kind returning that kind's own answer, then a panic.
//   - value: a value of activationKind is the first argument of byKind or the receiver of word(),
//     never a constant there, and nothing else, but where kindHome makes the kinds (their
//     constants, activationKinds, byKind's switch, a constant as the kind of an activation
//     built); one whose type the guard cannot read is found too.
//   - type: outside kindHome, activationKind is named by the kind field of activation alone.
//   - list: activationKinds is ranged over, in kindHome.
//   - word: word() is called by kindWordWriters outside kindHome, its result or what it is
//     joined into, through every +, an argument of one of the package's functions or added
//     to a script (+=), and by kindWordReaders in it.
//   - answer: an answer's type is named in kindHome alone, and inside a function there only by
//     its own constructor.
func (p *kindPackage) broken() []kindFinding {
	var found []kindFinding
	say := func(rule string, pos token.Pos, format string, args ...any) {
		found = append(found, kindFinding{rule, p.fset.Position(pos), fmt.Sprintf(format, args...)})
	}
	inHome := func(pos token.Pos) bool { return p.fset.Position(pos).Filename == kindHome }
	var files []*ast.File
	for _, name := range slices.Sorted(maps.Keys(p.files)) {
		// The package's own tests, not those of a package beside it.
		if p.files[name].Name.Name == "remote" {
			files = append(files, p.files[name])
		}
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	// Errors are the imports' alone, left out; a kind's value that got no type is found below.
	pkg, _ := (&types.Config{Importer: kindImports{}, Error: func(error) {}}).Check("remote", p.fset, files, info)
	scope := pkg.Scope()
	kindName, _ := scope.Lookup("activationKind").(*types.TypeName)
	by, _ := scope.Lookup("byKind").(*types.Func)
	list, _ := scope.Lookup("activationKinds").(*types.Var)
	if kindName == nil || by == nil || list == nil {
		return []kindFinding{{rule: "kinds", pos: token.Position{Filename: kindHome}, msg: "no activationKind, byKind or activationKinds"}}
	}
	kindType := kindName.Type()
	activation := scope.Lookup("activation")
	word, _, _ := types.LookupFieldOrMethod(kindType, false, pkg, "word")
	isKind := func(e ast.Expr) bool {
		tv, ok := info.Types[e]
		return ok && tv.IsValue() && types.Identical(tv.Type, kindType)
	}

	// kinds: every package-level value of the type, however it was declared.
	var kinds []types.Object
	for _, name := range scope.Names() {
		o := scope.Lookup(name)
		if _, isType := o.(*types.TypeName); isType || !types.Identical(o.Type(), kindType) {
			continue
		}
		kinds = append(kinds, o)
		if _, isConst := o.(*types.Const); !isConst || !inHome(o.Pos()) {
			say("kinds", o.Pos(), "%s is a kind declared outside %s's constants", name, kindHome)
		}
	}
	slices.SortFunc(kinds, func(a, b types.Object) int { return int(a.Pos() - b.Pos()) })
	var byDecl *ast.FuncDecl
	var listed []types.Object
	for _, d := range p.files[kindHome].Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if info.Defs[d.Name] == by {
				byDecl = d
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				v, ok := spec.(*ast.ValueSpec)
				if !ok || len(v.Names) != 1 || info.Defs[v.Names[0]] != list || len(v.Values) != 1 {
					continue
				}
				if lit, ok := v.Values[0].(*ast.CompositeLit); ok {
					for _, e := range lit.Elts {
						if id, ok := e.(*ast.Ident); ok {
							listed = append(listed, info.Uses[id])
						}
					}
				}
			}
		}
	}
	if !slices.Equal(listed, kinds) {
		say("kinds", list.Pos(), "activationKinds lists %v, the kinds are %v: a kind left out is one no reader of a mark's word knows", kindNames(listed), kindNames(kinds))
	}

	// byKind: the kind, then one answer a kind; a switch of one case a kind, then a panic.
	answers := map[types.Object]string{}
	var cases *ast.SwitchStmt
	var last ast.Stmt
	if byDecl == nil || byDecl.Body == nil {
		say("byKind", by.Pos(), "byKind is not a function of %s", kindHome)
	} else {
		params := by.Signature().Params()
		if params.Len() != len(kinds)+1 {
			say("byKind", by.Pos(), "byKind takes %d answers for %d kinds (%v): a kind needs an answer of its own type there, and every site then answers for it or does not compile", params.Len()-1, len(kinds), kindNames(kinds))
		}
		if body := byDecl.Body.List; len(body) == 2 {
			cases, _ = body[0].(*ast.SwitchStmt)
			last = body[1]
		}
		var tag *ast.Ident
		if cases != nil && cases.Init == nil {
			tag, _ = cases.Tag.(*ast.Ident)
		}
		if tag == nil || params.Len() == 0 || info.Uses[tag] != params.At(0) || !isPanic(last) || len(cases.Body.List) != params.Len()-1 {
			say("byKind", by.Pos(), "byKind is not a switch on its kind of one case an answer, then a panic")
			cases = nil
		}
		for i := 1; i < params.Len(); i++ {
			// The kind and its answer by their names, the cases in the answers' order: kindRelease
			// returns release's, a releaseAnswer, which forRelease makes.
			answer := params.At(i)
			named, _ := answer.Type().(*types.Named)
			if named == nil || answer.Name() == "" {
				say("byKind", answer.Pos(), "byKind's answer %d has no name or no type of its own", i)
				continue
			}
			answers[named.Obj()] = "for" + strings.ToUpper(answer.Name()[:1]) + answer.Name()[1:]
			if cases == nil {
				continue
			}
			clause := cases.Body.List[i-1].(*ast.CaseClause)
			var kind, returned types.Object
			if len(clause.List) == 1 {
				if id, ok := clause.List[0].(*ast.Ident); ok {
					kind = info.Uses[id]
				}
			}
			if len(clause.Body) == 1 {
				if r, ok := clause.Body[0].(*ast.ReturnStmt); ok && len(r.Results) == 1 {
					if sel, ok := r.Results[0].(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok {
							returned = info.Uses[id]
						}
					}
				}
			}
			if kind == nil || returned != answer || !strings.EqualFold(kind.Name(), "kind"+answer.Name()) || !strings.EqualFold(named.Obj().Name(), answer.Name()+"Answer") {
				say("byKind", clause.Pos(), "byKind's case %d is not one kind returning its own answer, %s, each named after the kind", i, answer.Name())
			}
		}
	}

	for _, file := range files {
		home := inHome(file.Pos())
		var stack []ast.Node
		// up is the node i levels above the one visited, its parent at 0.
		up := func(i int) ast.Node {
			if i >= len(stack) {
				return nil
			}
			return stack[len(stack)-1-i]
		}
		// within is the function declared around the node visited and whether the node is in its
		// body, and the package-level declaration around it otherwise.
		within := func(n ast.Node) (fn *ast.FuncDecl, body bool, decl *ast.GenDecl) {
			if len(stack) > 1 {
				fn, _ = stack[1].(*ast.FuncDecl)
				decl, _ = stack[1].(*ast.GenDecl)
			}
			return fn, fn != nil && fn.Body != nil && n.Pos() >= fn.Body.Pos(), decl
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			defer func() { stack = append(stack, n) }()
			fn, body, decl := within(n)
			name := ""
			if fn != nil {
				name = fn.Name.Name
			}
			// The value declared at the package's level around the node, at any depth.
			var v *ast.ValueSpec
			if decl != nil && len(stack) > 2 {
				v, _ = stack[2].(*ast.ValueSpec)
			}
			listSpec := v != nil && len(v.Names) == 1 && info.Defs[v.Names[0]] == list
			switch n := n.(type) {
			case *ast.SelectorExpr:
				// What the rules could not read is no pass.
				if _, typed := info.Types[n]; n.Sel.Name == "kind" && !typed {
					say("value", n.Pos(), "%s has no type the guard can read, %s coming through an import, which the guard leaves empty: put it in a variable declared with its type first", types.ExprString(n), types.ExprString(n.X))
				}
			case *ast.Ident:
				switch use := info.Uses[n]; {
				case use == nil:
				case use == kindName:
					field, _ := up(0).(*ast.Field)
					owner, _ := up(3).(*ast.TypeSpec)
					switch {
					case home:
					case field != nil && len(field.Names) == 1 && field.Names[0].Name == "kind" && owner != nil && owner.Name.Name == "activation":
					default:
						say("type", n.Pos(), "activationKind is named here: outside %s only activation's kind field holds a kind", kindHome)
					}
				case use == list:
					if r, ok := up(0).(*ast.RangeStmt); !home || !ok || r.X != ast.Expr(n) {
						say("list", n.Pos(), "activationKinds is read here: %s ranges over it (kindWords, byKindWord), and nothing else reads it", kindHome)
					}
				case answers[use] != "":
					if !home || body && name != answers[use] {
						say("answer", n.Pos(), "%s is named here: an answer is made by %s alone, so that each kind gets its own", n.Name, answers[use])
					}
				}
			case *ast.CallExpr:
				if callee(info, n) != word || word == nil {
					break
				}
				// What the word is joined into, through every +, and whether that is written:
				// handed to one of the package's own functions, which builds a script, or added
				// to the script.
				at := 0
				for {
					sum, _ := up(at).(*ast.BinaryExpr)
					if sum == nil || sum.Op != token.ADD {
						break
					}
					at++
				}
				written := false
				switch to := up(at).(type) {
				case *ast.CallExpr:
					f, _ := callee(info, to).(*types.Func)
					written = f != nil && f.Pkg() == pkg
				case *ast.AssignStmt:
					written = to.Tok == token.ADD_ASSIGN
				}
				switch {
				case home && slices.Contains(kindWordReaders, name):
				case !home && fn != nil && fn.Recv != nil && receiver(fn) == "activation" && slices.Contains(kindWordWriters, name) && written:
				default:
					say("word", n.Pos(), "a kind's word is asked here: outside %s it is written into a script by %v, and in it compared by %v, never read back or compared elsewhere, where a site that differs by kind answers through byKind", kindHome, kindWordWriters, kindWordReaders)
				}
			}
			e, ok := n.(ast.Expr)
			if !ok || !isKind(e) {
				return true
			}
			call, _ := up(0).(*ast.CallExpr)
			sel, _ := up(0).(*ast.SelectorExpr)
			called, _ := up(1).(*ast.CallExpr)
			key, _ := up(0).(*ast.KeyValueExpr)
			// A constant is a kind named: an activation's own is the one a site may hand on.
			constant := info.Types[e].Value != nil
			// A constructor's kind: an activation's kind field, set to one of the constants.
			built := false
			if lit, ok := up(1).(*ast.CompositeLit); ok && key != nil && key.Value == e && types.ExprString(key.Key) == "kind" {
				id, _ := e.(*ast.Ident)
				built = activation != nil && types.Identical(info.Types[lit].Type, activation.Type()) && id != nil && slices.Contains(kinds, info.Uses[id])
			}
			switch {
			case !constant && call != nil && callee(info, call) == by:
			case !constant && sel != nil && sel.X == e && word != nil && info.Uses[sel.Sel] == word && called != nil && called.Fun == ast.Expr(sel):
			case !home:
				say("value", n.Pos(), "%s is a kind's value used here: a site that differs by kind answers for every kind through byKind (forRelease, forRollback, forRestore), never by telling a kind apart itself", types.ExprString(e))
			case decl != nil && decl.Tok == token.CONST:
			case listSpec:
			case built:
			// byKind's own, its shape checked above: its switch's tag and cases, its panic's words.
			case fn != nil && fn == byDecl && cases != nil:
			default:
				say("value", n.Pos(), "%s is a kind's value used here: %s makes the kinds (their constants, activationKinds, byKind's switch, a constructor's kind) and otherwise hands one to byKind or asks its word, as every file does", types.ExprString(e), kindHome)
			}
			return true
		})
	}
	return found
}

// kindNames are the objects' names, "?" for one the guard could not resolve.
func kindNames(objs []types.Object) []string {
	names := []string{}
	for _, o := range objs {
		if o == nil {
			names = append(names, "?")
			continue
		}
		names = append(names, o.Name())
	}
	return names
}

// callee is what call calls, through its type arguments when it gives any.
func callee(info *types.Info, call *ast.CallExpr) types.Object {
	fun := call.Fun
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = f.X
	case *ast.IndexListExpr:
		fun = f.X
	}
	switch f := fun.(type) {
	case *ast.Ident:
		return info.Uses[f]
	case *ast.SelectorExpr:
		return info.Uses[f.Sel]
	}
	return nil
}

// receiver is the name of the type fn is a method of, through a pointer.
func receiver(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return ""
	}
	return strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*")
}

// isPanic says whether s is a call of panic.
func isPanic(s ast.Stmt) bool {
	e, ok := s.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := e.X.(*ast.CallExpr)
	return ok && types.ExprString(call.Fun) == "panic"
}
