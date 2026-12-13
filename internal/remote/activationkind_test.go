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

// An activation's kind is told apart in activationkind.go alone. Every other site hands an
// activation's kind to byKind, which takes one answer for each kind, each of its own type, and
// gives each kind its own: such a site answers for every kind or does not compile, and a kind
// added without its answer in byKind fails here, before any site could leave it out. No site
// reaches a kind another way: by its constant, its number, a conversion, a comparison, a switch,
// a variable, its word compared, a predicate of its own, or an answer built around forRelease,
// forRollback and forRestore. Read on the package's types, and proved on each of those ways
// written into the package, which must each fail it.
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

	const beside = "internal/remote/activationkindbypass.go"
	method := func(result, body string) string {
		return "package remote\n\nfunc (a *activation) bypass() " + result + " { " + body + " }\n"
	}
	for _, c := range []struct {
		// name is the way around byKind, rule the rule that finds it.
		name, rule string
		// added is a file beside the package's; at and to a change of the text of the file in,
		// kindHome without one.
		added, in, at, to string
	}{
		{name: "compared to a number", rule: "value", added: method("bool", "return a.kind == 2")},
		{name: "ordered", rule: "value", added: method("bool", "return a.kind > 0")},
		{name: "switched on", rule: "value", added: method("bool", "switch a.kind {\ncase 0:\nreturn true\n}\nreturn false")},
		{name: "compared to a conversion", rule: "type", added: method("bool", "return a.kind == activationKind(1)")},
		{name: "compared to a listed kind", rule: "list", added: method("bool", "return a.kind != activationKinds[0]")},
		{name: "kept in a variable", rule: "value", added: method("any", "k := a.kind\nreturn k")},
		{name: "handed to a function", rule: "value", added: method("int", "return len(make([]int, a.kind))")},
		{name: "set by a number", rule: "value", added: method("", "a.kind = 2")},
		{name: "built with a number", rule: "value", added: "package remote\n\nfunc bypass() *activation { return &activation{kind: 2} }\n"},
		{name: "its word compared to a literal", rule: "word", added: method("bool", `return a.kind.word() == "restore"`)},
		{name: "its word compared to the activity's", rule: "word",
			added: "package remote\n\nimport \"github.com/hanoii/devopsy-cli/internal/activity\"\n\nfunc (a *activation) bypass() bool { return a.kind.word() == activity.KindRestore }\n"},
		{name: "its word kept", rule: "word", added: method("bool", "w := a.kind.word()\nreturn w == \"restore\"")},
		{name: "its word written by another function", rule: "word", added: method("string", `return "kind " + a.kind.word()`)},
		{name: "its word written by another type's function", rule: "word",
			added: "package remote\n\ntype other struct{ a *activation }\n\nfunc (o other) head() string { return \"kind \" + o.a.kind.word() }\n"},
		{name: "its word compared where it is written", rule: "word", in: "internal/remote/activate.go",
			at: "\ts += activityHelpers(a.kind.word(), a.t.Path)\n", to: "\ts += activityHelpers(a.kind.word(), a.t.Path)\n\tif a.kind.word() == \"restore\" {\n\t\ts += \"\"\n\t}\n"},
		{name: "its word tested where it is written", rule: "word", in: "internal/remote/activate.go",
			at: "\ts += activityHelpers(a.kind.word(), a.t.Path)\n", to: "\ts += activityHelpers(a.kind.word(), a.t.Path)\n\tif strings.HasPrefix(a.kind.word(), \"re\") {\n\t\ts += \"\"\n\t}\n"},
		{name: "a method of the kind, called", rule: "value", added: method("bool", "return a.kind.restored()"),
			at: "\n// word is", to: "\nfunc (k activationKind) restored() bool { return k != kindRelease }\n\n// word is"},
		{name: "a method of the kind by a constant", rule: "value",
			at: "\n// word is", to: "\nfunc (k activationKind) restored() bool { return k != kindRelease }\n\n// word is"},
		{name: "a method of the kind by a number", rule: "value",
			at: "\n// word is", to: "\nfunc (k activationKind) restored() bool { return k > 1 }\n\n// word is"},
		{name: "a function of the kind's word", rule: "word",
			at: "\n// word is", to: "\nfunc restored(a *activation) bool { return a.kind.word() == \"restore\" }\n\n// word is"},
		{name: "a kind converted among the constants", rule: "kinds",
			at: "\tkindRestore\n)", to: "\tkindRestore\n\tkindSync = activationKind(4)\n)"},
		{name: "a kind converted beside the constants", rule: "kinds",
			at: "\n// word is", to: "\nconst kindRehearsal = activationKind(4)\n\n// word is"},
		{name: "a kind added with no answer", rule: "kinds", at: "\tkindRestore\n)", to: "\tkindRestore\n\tkindRehearsal\n)"},
		{name: "a kind declared in another file", rule: "kinds", added: "package remote\n\nconst kindExtra activationKind = 3\n"},
		{name: "a kind in a variable", rule: "kinds", at: "\n// word is", to: "\nvar kindLast = kindRestore\n\n// word is"},
		{name: "a kind left out of the list", rule: "kinds", at: "{kindRelease, kindRollback, kindRestore}", to: "{kindRelease, kindRollback}"},
		{name: "byKind's cases swapped", rule: "byKind",
			at: "\tcase kindRollback:\n\t\treturn rollback.v\n\tcase kindRestore:\n\t\treturn restore.v\n", to: "\tcase kindRollback:\n\t\treturn restore.v\n\tcase kindRestore:\n\t\treturn rollback.v\n"},
		{name: "byKind's last case a default", rule: "byKind", at: "\tcase kindRestore:\n\t\treturn restore.v\n", to: "\tdefault:\n\t\treturn restore.v\n"},
		{name: "a test of the kind in byKind", rule: "byKind",
			at: "\tswitch k {\n", to: "\tif k == kindRestore {\n\t\treturn rollback.v\n\t}\n\tswitch k {\n"},
		{name: "answers built around their types", rule: "answer",
			added: method("string", `return byKind(a.kind, forRelease("x"), rollbackAnswer[string](forRelease("x")), restoreAnswer[string]{})`)},
		{name: "answers built around their types in the home file", rule: "answer",
			at: "\n// word is", to: "\nfunc alike[T any](v T) rollbackAnswer[T] { return rollbackAnswer[T](forRelease(v)) }\n\n// word is"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := &kindPackage{fset: real.fset, files: maps.Clone(real.files)}
			changed, text := beside, c.added
			if c.added != "" {
				p.add(t, beside, c.added)
			}
			if c.at != "" {
				in := cmp.Or(c.in, kindHome)
				if strings.Count(texts[in], c.at) != 1 {
					t.Fatalf("%s holds %q %d times: the change this case makes there has nowhere to go", in, c.at, strings.Count(texts[in], c.at))
				}
				p.add(t, in, strings.Replace(texts[in], c.at, c.to, 1))
				if c.added == "" {
					changed, text = in, c.to
				}
			}
			found := p.broken()
			if !slices.ContainsFunc(found, func(f kindFinding) bool { return f.rule == c.rule && f.pos.Filename == changed }) {
				t.Errorf("the guard's %q rule passes this in %s:\n%s\nit found: %v", c.rule, changed, text, found)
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
//     and nothing else, but where kindHome makes the kinds (their constants, activationKinds,
//     byKind's switch, a constructor's kind).
//   - type: activationKind is named by the kind field of activation, and in kindHome by the
//     constants, activationKinds, byKind and word.
//   - list: activationKinds is ranged over, in kindHome.
//   - word: word() is called by kindWordWriters outside kindHome, its result an argument of
//     one of the package's functions or joined to a string, and by kindWordReaders in it.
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
		cased := map[types.Object]bool{}
		for i := 1; i < params.Len(); i++ {
			// The kind and its answer by their place, and by their names: kindRelease returns
			// release's, a releaseAnswer, which forRelease makes.
			answer := params.At(i)
			named, _ := answer.Type().(*types.Named)
			if named == nil || i > len(kinds) {
				say("byKind", answer.Pos(), "byKind's answer %s has no kind or no type of its own", answer.Name())
				continue
			}
			answers[named.Obj()] = "for" + strings.TrimPrefix(kinds[i-1].Name(), "kind")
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
			if kind != kinds[i-1] || returned != answer || !strings.EqualFold(kind.Name(), "kind"+answer.Name()) || !strings.EqualFold(named.Obj().Name(), answer.Name()+"Answer") {
				say("byKind", clause.Pos(), "byKind's case %d is not %s returning its own answer, %s, an answer type named after it", i, kinds[i-1].Name(), answer.Name())
				continue
			}
			cased[kind] = true
		}
		for _, k := range kinds {
			if !cased[k] {
				say("byKind", by.Pos(), "byKind has no case for %s: a kind with no case there has no answer anywhere", k.Name())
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
					say("value", n.Pos(), "%s has no type the guard can read", types.ExprString(n))
				}
			case *ast.Ident:
				switch use := info.Uses[n]; {
				case use == nil:
				case use == kindName:
					field, _ := up(0).(*ast.Field)
					owner, _ := up(3).(*ast.TypeSpec)
					switch {
					case !home && field != nil && len(field.Names) == 1 && field.Names[0].Name == "kind" && owner != nil && owner.Name.Name == "activation":
					case home && v != nil && (decl.Tok == token.CONST && v.Type == ast.Expr(n) || listSpec):
					case home && fn != nil && !body && (info.Defs[fn.Name] == by || info.Defs[fn.Name] == word):
					default:
						say("type", n.Pos(), "activationKind is named here: outside %s only activation's kind field holds a kind, and in it the constants, activationKinds, byKind and word", kindHome)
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
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "byKind" && (len(n.Args) == 0 || !isKind(n.Args[0])) {
					say("value", n.Pos(), "byKind's kind has no type the guard can read")
				}
				if callee(info, n) != word || word == nil {
					break
				}
				// An argument of one of the package's own functions, which builds a script.
				arg := false
				if to, ok := up(0).(*ast.CallExpr); ok {
					f, _ := callee(info, to).(*types.Func)
					arg = f != nil && f.Pkg() == pkg
				}
				sum, _ := up(0).(*ast.BinaryExpr)
				switch {
				case home && slices.Contains(kindWordReaders, name):
				case !home && fn != nil && fn.Recv != nil && receiver(fn) == "activation" && slices.Contains(kindWordWriters, name) && (arg || sum != nil && sum.Op == token.ADD):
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
			sw, _ := up(0).(*ast.SwitchStmt)
			_, clause := up(0).(*ast.CaseClause)
			switch {
			case call != nil && callee(info, call) == by && len(call.Args) > 0 && call.Args[0] == e:
			case sel != nil && sel.X == e && word != nil && info.Uses[sel.Sel] == word && called != nil && called.Fun == ast.Expr(sel):
			case !home:
				say("value", n.Pos(), "%s is a kind's value used here: a site that differs by kind answers for every kind through byKind (forRelease, forRollback, forRestore), never by telling a kind apart itself", types.ExprString(e))
			case decl != nil && decl.Tok == token.CONST:
			case listSpec:
			case key != nil && key.Value == e && types.ExprString(key.Key) == "kind":
			case fn != nil && fn == byDecl && cases != nil && (sw == cases && sw.Tag == e || clause && up(2) == ast.Node(cases) || slices.Contains(stack, ast.Node(last))):
			case fn != nil && fn == byDecl && cases != nil:
				say("byKind", n.Pos(), "%s is a kind's value in byKind outside its switch's tag and cases", types.ExprString(e))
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
