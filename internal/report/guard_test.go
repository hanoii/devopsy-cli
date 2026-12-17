package report

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// Everything devopsy says goes through this package (or --say, for the
// scripts): no other code spells out the prefix or writes to stderr
// itself, so the format can change here alone. Help, which is a
// document, is the exception.
func TestNothingSaysAround(t *testing.T) {
	t.Parallel()
	// A command's "$ " too: report lays every one out (Fix, Hint).
	// A code anywhere, written or built (W%04d), and a coded message's line for a reader who
	// passes it on: report builds both from the registry (Code).
	// A message's lines laid out (report.Lines) only for report to write: written by the caller,
	// a session's writer, which proves only what a Logger gives it, sends them unproven.
	said := regexp.MustCompile(`(^|[^\\a-z])["` + "`" + `]devopsy: |\\"devopsy: |Fprint(f|ln)?\((os\.Stderr|errOut)\b|["` + "`" + `']\$ |\\"\$ |\bW[0-9]{4}\b|W%0?4d|to the server's admin|\breport\.Lines\(`)
	allowed := []struct{ file, line string }{
		// Usage, devopsy's help: printed as it is.
		{"internal/cli/help.go", "`devopsy: docker compose for projects"},
		// A script's own lines, framed by the script (framedLines), for a run without the
		// server's devopsy.
		{"internal/remote/say.go", "framedLines(report.Lines(lv, msg, details, remedies)...)"},
	}
	for _, f := range sources.Go(t, false) {
		if strings.HasPrefix(f.Path, "internal/report/") {
			continue
		}
	lines:
		for i, line := range strings.Split(string(f.Data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") || !said.MatchString(line) {
				continue
			}
			for _, a := range allowed {
				if f.Path == a.file && strings.Contains(line, a.line) {
					continue lines
				}
			}
			t.Errorf("%s:%d says something around report: %s", f.Path, i+1, strings.TrimSpace(line))
		}
		angledCommands(t, f)
	}
}

// angledCommands fails a command offered (report.Fix's, Hint's or Offer's commands, a
// Remedy's Cmds) holding a placeholder in angle brackets: copied, a shell reads <x> as a
// redirection. A value devopsy cannot know is a Placeholder, in braces.
func angledCommands(t *testing.T, f sources.File) {
	t.Helper()
	angled := regexp.MustCompile(`<[a-z][a-z0-9 -]*>`)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, f.Path, f.Data, 0)
	if err != nil {
		t.Fatal(err)
	}
	check := func(n ast.Node) {
		ast.Inspect(n, func(m ast.Node) bool {
			if lit, ok := m.(*ast.BasicLit); ok && lit.Kind == token.STRING && angled.MatchString(lit.Value) {
				t.Errorf("%s:%d offers a command with a placeholder in angle brackets: %s", f.Path, fset.Position(lit.Pos()).Line, lit.Value)
			}
			return true
		})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, isIdent := sel.X.(*ast.Ident); !isIdent || x.Name != "report" {
				return true
			}
			// The commands follow the text: Offer's after its kind too.
			from := map[string]int{"Fix": 1, "Hint": 1, "Offer": 2}[sel.Sel.Name]
			for i, a := range n.Args {
				if from > 0 && i >= from {
					check(a)
				}
			}
		case *ast.KeyValueExpr:
			if k, ok := n.Key.(*ast.Ident); ok && k.Name == "Cmds" {
				check(n.Value)
			}
		}
		return true
	})
}

// An error is said whole (failErr, report.Fail, report.SayErr at any level, Logger.Words for a
// detail): its details, its fixes, the failures it carries and the lines it was said in (Said)
// travel with it, and a command's exit is its code; one built from another wraps it (%w,
// Failure.Err, report.Wrapf). Its text (err.Error(), or %v or %s of an error) keeps only its
// first message, so no say or fail helper takes it (report's, any Logger's at every level,
// SayCode, cmd/devopsy's fail), no error is made of it (errors.New, fmt.Errorf, report.Errorf
// and Wrapf), and no Failure's or cli.ExitError's message or details hold it. Read on the syntax tree, so a statement over several
// lines is one; an error is an .Error() call, or an argument named as one (err, rerr, x.Err).
func TestErrorsSaidWhole(t *testing.T) {
	t.Parallel()
	sayers := map[string]bool{"Say": true, "SayErr": true, "SayAll": true, "Sayf": true, "SayCode": true, "Info": true, "Warn": true, "Error": true, "Fail": true, "Debug": true, "Trace": true, "PassOn": true}
	errName := regexp.MustCompile(`^([a-z]*[eE]rr|err[A-Z]\w*)$`)
	// allowed is each place an error's text stays on purpose, with its reason.
	allowed := []struct{ file, text string }{
		// A step's refusal says the command's message alone: the fix it carries is the command
		// to type instead, and a step is fixed in the config.
		{"cmd/devopsy/remote.go", `errors.New(step + ": " + err.Error())`},
		// Several refusals of a compose file are one refusal's details, each in its own words
		// without its "refused: " (refusals): they are words, never failures under it.
		{"cmd/devopsy/door.go", `strings.TrimPrefix(r.Error(), "refused: ")`},
	}
	// textOf says whether e holds an error's text: an .Error() call, or, as the argument of a
	// format whose verb for it is %v or %s, an error by its name.
	isErrorCall := func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || len(c.Args) != 0 {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "Error"
	}
	holdsErrorCall := func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(m ast.Node) bool {
			if isErrorCall(m) {
				found = true
			}
			return !found
		})
		return found
	}
	isErr := func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return errName.MatchString(e.Name)
		case *ast.SelectorExpr:
			return e.Sel.Name == "err" || e.Sel.Name == "Err"
		}
		return false
	}
	verb := regexp.MustCompile(`%[-+# 0-9.*]*[a-zA-Z%]`)
	// formatsErr: a call whose format, its argument at, gives an error argument %v or %s.
	formatsErrAt := func(c *ast.CallExpr, at int) bool {
		if len(c.Args) < at+2 {
			return false
		}
		lit, ok := c.Args[at].(*ast.BasicLit)
		if !ok {
			return false
		}
		f, err := strconv.Unquote(lit.Value)
		if err != nil {
			return false
		}
		var verbs []string
		for _, v := range verb.FindAllString(f, -1) {
			if v != "%%" {
				verbs = append(verbs, v[len(v)-1:])
			}
		}
		for i, a := range c.Args[at+1:] {
			if i < len(verbs) && (verbs[i] == "v" || verbs[i] == "s") && isErr(a) {
				return true
			}
		}
		return false
	}
	formatsErr := func(c *ast.CallExpr) bool { return formatsErrAt(c, 0) }
	fmtCall := func(n ast.Node, names ...string) (*ast.CallExpr, bool) {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return nil, false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return nil, false
		}
		x, ok := sel.X.(*ast.Ident)
		return c, ok && x.Name == "fmt" && slices.Contains(names, sel.Sel.Name)
	}
	// holdsText: n holds an error's text, an .Error() call or a fmt.Sprintf of one.
	holdsText := func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(m ast.Node) bool {
			if isErrorCall(m) {
				found = true
			} else if c, ok := fmtCall(m, "Sprintf"); ok && formatsErr(c) {
				found = true
			}
			return !found
		})
		return found
	}
	for _, f := range sources.Go(t, false) {
		if strings.HasPrefix(f.Path, "internal/report/") || !strings.HasPrefix(f.Path, "cmd/") && !strings.HasPrefix(f.Path, "internal/") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.Path, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		flag := func(n ast.Node) {
			text := string(f.Data[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
			for _, a := range allowed {
				if strings.HasPrefix(f.Path, a.file) && strings.Contains(text, a.text) {
					return
				}
			}
			t.Errorf("%s:%d makes an error's text alone into words: %s", f.Path, fset.Position(n.Pos()).Line, strings.Join(strings.Fields(text), " "))
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				switch fun := n.Fun.(type) {
				case *ast.SelectorExpr:
					if x, ok := fun.X.(*ast.Ident); ok && x.Name == "errors" && fun.Sel.Name == "New" && holdsText(n) {
						flag(n)
					} else if c, ok := fmtCall(n, "Errorf"); ok && (holdsErrorCall(c) || formatsErr(c)) {
						flag(n)
					} else if x, ok := fun.X.(*ast.Ident); ok && x.Name == "report" && (fun.Sel.Name == "Errorf" || fun.Sel.Name == "Wrapf") && (holdsErrorCall(n) || formatsErrAt(n, 1)) {
						flag(n)
					} else if sayers[fun.Sel.Name] && len(n.Args) > 0 && holdsText(n) {
						flag(n)
					}
				case *ast.Ident:
					if fun.Name == "fail" && strings.HasPrefix(f.Path, "cmd/devopsy/") && holdsText(n) {
						flag(n)
					}
				}
			case *ast.CompositeLit:
				typ := ""
				switch t := n.Type.(type) {
				case *ast.Ident:
					typ = t.Name
				case *ast.SelectorExpr:
					typ = t.Sel.Name
				}
				if typ == "Failure" || typ == "ExitError" {
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && (k.Name == "Msg" || k.Name == "Details") && holdsText(kv.Value) {
								flag(kv)
							}
						}
					}
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Msg" || sel.Sel.Name == "Details") && i < len(n.Rhs) && holdsText(n.Rhs[i]) {
						flag(n)
					}
				}
			}
			return true
		})
	}
}

// A fake passwd line in a test names its user by a uid no login has:
// 61000 and up, or the running user's own through the test's helpers
// (loginLine, os.Getuid). A literal in the login range (1000 to 49999)
// is some machine's real user: GitHub's runner is uid 1001, so a fake
// user there was the runner on CI and someone else locally, and a test
// passed on one and failed on the other. The project users' range
// (door.ProjectIDMin to ProjectIDMax) and system ids stay usable.
func TestFakeUsersOwnNoLoginUID(t *testing.T) {
	t.Parallel()
	line := regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.-]*:x:([0-9]+):[0-9]+:`)
	for _, f := range sources.Go(t, true) {
		if !strings.HasSuffix(f.Path, "_test.go") {
			continue
		}
		for i, l := range strings.Split(string(f.Data), "\n") {
			for _, m := range line.FindAllStringSubmatch(l, -1) {
				var uid int
				fmt.Sscan(m[1], &uid)
				if uid >= 1000 && uid <= 49999 {
					t.Errorf("%s:%d: a fake user with uid %d, a real login's range: use 61000 and up, or loginLine: %s", f.Path, i+1, uid, m[0])
				}
			}
		}
	}
}

// Unit tests run in parallel (AGENTS.md, Checks): every
// test calls t.Parallel() first, or says why not in its doc comment, on
// a line starting "Not parallel:" (it sets the environment, a global, or
// checks a latency the parallel tests would load). A parallel test never
// assigns a package-level variable: the others read it meanwhile. Go
// itself refuses t.Setenv in a parallel test, and -race finds a helper
// that sets a global.
func TestTestsParallel(t *testing.T) {
	t.Parallel()
	root := sources.Root(t)
	for _, dir := range sources.Dirs(t, "cmd", "internal") {
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, filepath.Join(root, dir), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, pkg := range pkgs {
			globals := map[string]bool{}
			for _, f := range pkg.Files {
				for _, decl := range f.Decls {
					if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.VAR {
						for _, s := range g.Specs {
							for _, n := range s.(*ast.ValueSpec).Names {
								globals[n.Name] = true
							}
						}
					}
				}
			}
			for file, f := range pkg.Files {
				if strings.HasSuffix(file, "_test.go") {
					checkParallel(t, fset, dir+"/"+filepath.Base(file), f, globals)
				}
			}
		}
	}
}

func checkParallel(t *testing.T, fset *token.FileSet, file string, f *ast.File, globals map[string]bool) {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Name.Name == "TestMain" ||
			len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) != 1 {
			continue
		}
		where := fmt.Sprintf("%s:%d %s", file, fset.Position(fn.Pos()).Line, fn.Name.Name)
		serial := fn.Doc != nil && regexp.MustCompile(`(?m)^// Not parallel: \S`).MatchString(commentText(fn.Doc))
		parallel := false
		if len(fn.Body.List) > 0 {
			if call, ok := fn.Body.List[0].(*ast.ExprStmt); ok {
				if c, ok := call.X.(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok && sel.Sel.Name == "Parallel" && id.Name == fn.Type.Params.List[0].Names[0].Name {
							parallel = true
						}
					}
				}
			}
		}
		switch {
		case parallel && serial:
			t.Errorf("%s calls t.Parallel() and says it is not parallel", where)
		case !parallel && !serial:
			t.Errorf("%s neither calls t.Parallel() first nor says why not (a \"// Not parallel: <why>\" line in its doc comment)", where)
		case parallel:
			said := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				a, ok := n.(*ast.AssignStmt)
				if !ok || a.Tok == token.DEFINE {
					return true
				}
				for _, l := range a.Lhs {
					// A package-level name, not one declared in the test.
					if id, ok := l.(*ast.Ident); ok && globals[id.Name] && !said[id.Name] && (id.Obj == nil || id.Obj.Pos() < fn.Pos() || id.Obj.Pos() > fn.End()) {
						said[id.Name] = true
						t.Errorf("%s is parallel and sets %s, a package-level variable", where, id.Name)
					}
				}
				return true
			})
		}
	}
}

// A package whose tests run without the race detector (AGENTS.md, Checks: the first go test
// line of its command and of ci.yml, which list the same packages, each left out of the -race
// line), other than the script packages, whose tests fail on time under it, has no concurrency
// of its own, its tests included: no go statement, channel, select or sync import. Such a
// package runs only without -race, so a race it started would go unseen.
func TestRaceFreePackagesHaveNoConcurrency(t *testing.T) {
	t.Parallel()
	root := sources.Root(t)
	scripts := map[string]bool{"cmd/devopsy": true, "internal/remote": true}
	var plain []string
	for _, file := range []string{".github/workflows/ci.yml", "AGENTS.md"} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		listed, raced, ok := raceSplit(string(data))
		if !ok {
			t.Fatalf("%s has no go test line with -parallel 16 and none with -race", file)
		}
		if plain == nil {
			plain = listed
		} else if strings.Join(listed, " ") != strings.Join(plain, " ") {
			t.Errorf("%s runs %v without -race, ci.yml %v", file, listed, plain)
		}
		for _, p := range listed {
			if !raced[p] {
				t.Errorf("%s runs %s without -race and leaves it in the -race line too", file, p)
			}
		}
	}
	for _, dir := range plain {
		if scripts[dir] {
			continue
		}
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, filepath.Join(root, dir), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(pkgs) == 0 {
			t.Errorf("%s, run without -race, holds no Go package", dir)
		}
		for _, pkg := range pkgs {
			for _, f := range pkg.Files {
				for _, n := range concurrency(f) {
					t.Errorf("%s: %s, in a package run without -race", fset.Position(n.Pos()), concurrent(n))
				}
			}
		}
	}
}

// raceSplit reads a Checks command (ci.yml's steps, through scripts/test-times, AGENTS.md's command): the packages its go
// test lines without -race name (./x as x, sorted), and those its -race line leaves out (grep -v -e /x).
func raceSplit(text string) (plain []string, raced map[string]bool, ok bool) {
	raced = map[string]bool{}
	seenPlain, seenRace := false, false
	for _, line := range strings.Split(text, "\n") {
		switch {
		case testLine(line, "-count=1 -parallel 16 ") && !strings.Contains(line, "-race"):
			seenPlain = true
			for _, w := range strings.Fields(line) {
				if strings.HasPrefix(w, "./") {
					plain = append(plain, strings.TrimPrefix(w, "./"))
				}
			}
		case testLine(line, "-count=1 -race "):
			seenRace = true
			for _, m := range regexp.MustCompile(`-e /([a-z0-9/_-]+)`).FindAllStringSubmatch(line, -1) {
				raced[m[1]] = true
			}
		}
	}
	slices.Sort(plain)
	return plain, raced, seenPlain && seenRace
}

// testLine is whether line runs go test with flags, itself or through scripts/test-times (CI).
func testLine(line, flags string) bool {
	return strings.Contains(line, "go test "+flags) || strings.Contains(line, "scripts/test-times "+flags)
}

// concurrency is every node of f that runs or syncs code at once: a go statement, a channel's
// type, a send, a receive, a select, an import of sync or sync/atomic.
func concurrency(f *ast.File) []ast.Node {
	var found []ast.Node
	for _, imp := range f.Imports {
		if imp.Path.Value == `"sync"` || imp.Path.Value == `"sync/atomic"` {
			found = append(found, imp)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt, *ast.ChanType, *ast.SendStmt, *ast.SelectStmt:
			found = append(found, n)
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found = append(found, n)
			}
		}
		return true
	})
	return found
}

// concurrent names what concurrency found.
func concurrent(n ast.Node) string {
	switch n := n.(type) {
	case *ast.GoStmt:
		return "a go statement"
	case *ast.ChanType:
		return "a channel"
	case *ast.SendStmt:
		return "a send on a channel"
	case *ast.SelectStmt:
		return "a select"
	case *ast.ImportSpec:
		return "an import of " + n.Path.Value
	}
	return "a receive from a channel"
}

// commentText is a doc comment's lines as written, "// " included.
func commentText(g *ast.CommentGroup) string {
	var b strings.Builder
	for _, c := range g.List {
		b.WriteString(c.Text + "\n")
	}
	return b.String()
}

// Every DEVOPSY_TEST_* variable a test skips itself without is set in a workflow (e2e.yml's
// nightly jobs): a gate no workflow sets is a test that never runs, and what it pins (the real
// buildx's words, an activation's cuts) drifts without a word.
func TestEveryGatedTestRunsInAWorkflow(t *testing.T) {
	t.Parallel()
	flows, err := filepath.Glob(filepath.Join(sources.Root(t), ".github", "workflows", "*.yml"))
	if err != nil || len(flows) == 0 {
		t.Fatalf("no workflow found: %v", err)
	}
	var set strings.Builder
	for _, f := range flows {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		set.Write(b)
	}
	// A gate: a test that skips itself unless its variable is set.
	gate := regexp.MustCompile(`if os\.Getenv\("(DEVOPSY_TEST_[A-Z0-9_]+)"\) == "" \{\n\s*t\.Skip`)
	seen := map[string]bool{}
	for _, f := range sources.Go(t, true) {
		for _, m := range gate.FindAllSubmatch(f.Data, -1) {
			name := string(m[1])
			if seen[name] {
				continue
			}
			seen[name] = true
			if !strings.Contains(set.String(), name+":") {
				t.Errorf("%s gates a test (%s) and no workflow sets it: that test never runs", name, f.Path)
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no gated test found: the gates are written another way")
	}
}
