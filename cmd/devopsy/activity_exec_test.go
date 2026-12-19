package main

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Every devopsy marks what it starts or execs nested (remote.NestedEnv), a project command and
// a capability among them, whatever the project's .env sets: the caller's environment wins, and
// the marker is set before any project file loads.
func TestNestedMarkerReachesWhatDevopsyRuns(t *testing.T) {
	t.Parallel()
	dot := filepath.Join(t.TempDir(), ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	write(t, filepath.Join(dot, ".env"), remote.NestedEnv+"=\n", 0o644)
	show := "#!/bin/sh\necho \"nested=${" + remote.NestedEnv + "-unset}\"\n"
	write(t, filepath.Join(dot, "commands", "show"), show, 0o755)
	write(t, filepath.Join(dot, "capabilities", "x", "show"), show, 0o755)
	for _, args := range [][]string{{"show"}, {"--capability", "x", "show"}} {
		if out, code := runDevopsy(t, filepath.Dir(dot), nil, args...); code != 0 || !strings.Contains(out, "nested=1\n") {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
	}
}

// execSummary is each line of ls written for what devopsy ran (PhaseExec) or a read, as
// "<kind> <verb or command or what> <service or changed> [redirected] [interactive] [shown]
// [count=<n>]", with the env and the release they name checked against env and release.
func execSummary(t *testing.T, ls []activity.Line, env, release string) []string {
	t.Helper()
	var out []string
	for _, l := range ls {
		if l.Phase != activity.PhaseExec && l.Kind != activity.KindRead {
			continue
		}
		if l.Env != env || l.Release != release {
			t.Errorf("%s: env %q release %q, want %q %q", l.Msg, l.Env, l.Release, env, release)
		}
		w := []string{l.Kind, cmp.Or(l.Verb, l.Command, l.What, "-"), cmp.Or(l.Service, strings.Join(l.Changed, ","), "-")}
		if len(l.Redirected) > 0 {
			w = append(w, "redirected="+strings.Join(l.Redirected, ","))
		}
		if l.Interactive {
			w = append(w, "interactive")
		}
		if l.Shown {
			w = append(w, "shown")
		}
		if l.Count > 0 {
			w = append(w, fmt.Sprintf("count=%d", l.Count))
		}
		out = append(out, strings.Join(w, " "))
	}
	return out
}

// What devopsy runs on a target writes its line, typed at the target: a compose word, its
// services among its words past the verb's flags as compose reads them (one for exec, run, cp,
// attach, export and commit, the first word alone, a command word that names one never taken, its
// command's own --dry-run included; a value flag's value dropped, --help as one too; rm's -f,
// run's -p and pull's --parallel the verb's own, compose taking no global flag after the verb),
// compose's flags before the verb that point it elsewhere naming no service but redirected (-p
// and -f with their values apart or attached, the hidden --workdir); a word devopsy's table of
// compose's verbs lacks with no verb; config a read; a project command by name, the words its
// script runs through devopsy none; --shell interactive, and with a command counted, a word that
// names no service of the release's no service; --env, --debug env and a typed --env-trace
// reads, shown where values are; nothing for a word that only reads or for --dry-run. A typed
// --run-step's words write theirs, the same called nested none. exec is counted: three in an
// hour are one line, the rest pending in --activity.
func TestExecLines(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "commands", "inner"), "#!/bin/sh\n"+proofKept+"devopsy up -d >/dev/null\ndevopsy --env >/dev/null\ndevopsy -- config >/dev/null\ndevopsy exec app true >/dev/null\n", 0o755)
	s.releaseProd(nil)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	anyCompose(t, s)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"up", "-d", "app", "db"}, "compose up app,db"},
		{[]string{"exec", "app", "db"}, "compose exec app"},
		{[]string{"exec", "-u", "app", "sh", "app"}, "compose exec -"},
		{[]string{"--", "-p", "other", "up", "app"}, "compose up - redirected=-p"},
		{[]string{"--", "-pother", "up", "-d", "app"}, "compose up - redirected=-p"},
		{[]string{"--", "-fother.yaml", "up", "-d", "app"}, "compose up - redirected=-f"},
		{[]string{"--", "--workdir", "ps", "up", "app"}, "compose up - redirected=--workdir"},
		{[]string{"--", "--workdir", "/elsewhere", "exec", "app", "true"}, "compose exec - redirected=--workdir"},
		{[]string{"exec", "db", "tool", "--dry-run"}, "compose exec db"},
		{[]string{"pull", "--parallel", "app"}, "compose pull app"},
		{[]string{"build", "--build-arg", "--help", "app"}, "compose build app"},
		{[]string{"rm", "-f", "app"}, "compose rm app"},
		{[]string{"run", "-p", "8080:80", "app", "true"}, "compose run app"},
		{[]string{"--", "export", "-o", "out.tar", "db"}, "compose export db"},
		{[]string{"--", "cp", "app:/a", "./b"}, "compose cp app"},
		{[]string{"--", "commit", "app", "db"}, "compose commit app"},
		{[]string{"--", "frobnicate", "app"}, "compose - app"},
		{[]string{"ps"}, ""},
		{[]string{"logs", "-f", "app"}, ""},
		{[]string{"up", "-d", "--dry-run"}, ""},
		{[]string{"config"}, "read config - shown"},
		{[]string{"--env"}, "read env -"},
		{[]string{"--env", "--show"}, "read env - shown"},
		{[]string{"--debug", "env"}, "read debug -"},
		{[]string{"inner"}, "command inner -"},
		{[]string{"--shell", "app"}, "shell - app interactive"},
		{[]string{"--shell", "app", "--", "true"}, "shell - app"},
		{[]string{"--shell", "notaservice", "--", "true"}, "shell - -"},
		{[]string{"--run-step", "up", "-d"}, "compose up -"},
	} {
		before := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, c.args...)...)
		if code != 0 {
			t.Errorf("%v (%d):\n%s", c.args, code, out)
			continue
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != c.want {
			t.Errorf("%v: %q, want %q\n%s", c.args, got, c.want, out)
		}
	}
	// Typed in a host shell, a hidden flag's words write theirs (--env-trace, a read, every
	// definition unmasked), and the same words called nested, as a script's are, none.
	current := filepath.Join(s.root, "shop", "prod", "current")
	for _, c := range []struct {
		nested bool
		args   []string
		want   string
	}{
		{false, []string{cli.EnvTraceFlag}, "read trace - shown"},
		{true, []string{cli.EnvTraceFlag}, ""},
		{true, []string{remote.RunStepFlag, "up", "-d"}, ""},
		{true, []string{"--env"}, ""},
		{true, []string{"--", "config"}, ""},
	} {
		before := len(activityLines(t, host))
		env := []string{"FAKE_ANY_COMPOSE=1"}
		if c.nested {
			env = append(env, remote.NestedEnv+"=1")
		}
		if out, err := onServer(s, host, current, env, c.args...); err != nil {
			t.Fatalf("%v: %v\n%s", c.args, err, out)
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != c.want {
			t.Errorf("%v nested %v: %q, want %q", c.args, c.nested, got, c.want)
		}
	}
	// Counted: the first exec of the hour wrote its line, the next ones pending.
	for range 2 {
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "exec", "app", "db"); code != 0 {
			t.Fatalf("exec (%d):\n%s", code, out)
		}
	}
	out, code := s.run(nil, "@prod", "--activity", "--json")
	var pending []activity.Entry
	for _, raw := range strings.Split(strings.TrimSpace(out), "\n") {
		if e := activity.Parse(raw); e.Pending != "" {
			pending = append(pending, e)
		}
	}
	if code != 0 || len(pending) != 1 || pending[0].Pending != activity.PendingSoFar || pending[0].Line.Count != 2 || pending[0].Line.Service != "app" {
		t.Errorf("--activity's pending counts (%d): %+v\n%s", code, pending, out)
	}
}

// anyCompose has s's fake docker take any compose call with FAKE_ANY_COMPOSE set (a word the
// test runs for its line alone), the shared fake every other.
func anyCompose(t *testing.T, s *syncSetup) {
	t.Helper()
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	s.fake("docker", "#!/bin/sh\n"+proofKept+`if [ -n "${FAKE_ANY_COMPOSE:-}" ] && [ "$1" = compose ]; then case "$*" in *" config --format json"|*" config --services") ;; *) exit 0 ;; esac; fi
exec `+remote.Quote(filepath.Join(shared, "docker"))+` "$@"
`)
}

// onServer runs the server's devopsy in dir as s's deploy user, its log under host, with env.
func onServer(s *syncSetup, host, dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = append(append(slices.Clone(s.env), remote.HostRootEnv+"="+host), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A line's env and release are the release's wherever in it a command runs (releasePlace): from
// a subdirectory through current, from releases/<id>/code, with the release root reached
// through a link, and with the project's directory moved to another disk and linked back, as
// the server's listing takes an environment. The cost's order: a word that only reads and a
// nested call never reach the append (with the log's path one no append opens, the count of
// lines not written stays), where a word that writes does.
func TestExecLinePlaceAndCost(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	base := filepath.Join(s.root, "shop", "prod")
	sub := filepath.Join(base, "releases", id, "code", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	link := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(s.root, link); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+link+"\n", 0o644)
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	for _, c := range []struct {
		dir string
		env []string
	}{
		{filepath.Join(base, "current", "sub"), nil},
		{filepath.Join(base, "releases", id, "code"), nil},
		{filepath.Join(base, "current"), []string{"DEVOPSY_HOME=" + home}},
	} {
		before := len(activityLines(t, host))
		if out, err := onServer(s, host, c.dir, append([]string{"FAKE_ANY_COMPOSE=1"}, c.env...), "up", "-d"); err != nil {
			t.Fatalf("%s: %v\n%s", c.dir, err, out)
		}
		if got := execSummary(t, activityLines(t, host)[before:], "shop/prod", id); len(got) != 1 {
			t.Errorf("%s %v: %q", c.dir, c.env, got)
		}
	}
	disk := filepath.Join(filepath.Dir(s.root), "disk")
	if err := os.Mkdir(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(s.root, "shop"), filepath.Join(disk, "shop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "shop"), filepath.Join(s.root, "shop")); err != nil {
		t.Fatal(err)
	}
	before := len(activityLines(t, host))
	if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "up", "-d"); code != 0 {
		t.Fatalf("up through the link (%d):\n%s", code, out)
	}
	if got := execSummary(t, activityLines(t, host)[before:], "shop/prod", id); len(got) != 1 {
		t.Errorf("an up in a project linked from another disk: %q", got)
	}
	log := filepath.Join(host, activity.Path)
	if err := os.Rename(log, log+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o755); err != nil {
		t.Fatal(err)
	}
	unwritten := filepath.Join(filepath.Dir(s.root), "home", "activity-unwritten")
	for _, c := range []struct {
		env    []string
		args   []string
		writes bool
	}{
		{nil, []string{"ps"}, false},
		{[]string{remote.NestedEnv + "=1"}, []string{"up", "-d"}, false},
		{nil, []string{"up", "-d"}, true},
	} {
		was := activity.UnwrittenCount(unwritten)
		if out, err := onServer(s, host, filepath.Join(base, "current"), append([]string{"FAKE_ANY_COMPOSE=1"}, c.env...), c.args...); err != nil {
			t.Fatalf("%v: %v\n%s", c.args, err, out)
		}
		if now := activity.UnwrittenCount(unwritten); (now > was) != c.writes {
			t.Errorf("%v %v: lines not written %d, then %d", c.env, c.args, was, now)
		}
	}
}

// A --destroy typed in place in a release, and a typed --destroy-data, write that a destroy
// started there before anything goes; the destroy an operator runs (@prod --destroy) calls
// --destroy-data nested and writes its own operation alone.
func TestDestroyInPlaceLine(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	current := filepath.Join(s.root, "shop", "prod", "current")
	for _, args := range [][]string{{"--destroy-data"}, {"--destroy", "--yes"}} {
		before := len(activityLines(t, host))
		if out, err := onServer(s, host, current, nil, args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", id), "\n"); got != "destroy-in-place - -" {
			t.Errorf("%v: %q", args, got)
		}
	}
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("@prod --destroy (%d):\n%s", code, out)
	}
	for _, l := range activityLines(t, host)[before:] {
		if l.Phase == activity.PhaseExec || l.Kind == activity.KindRead {
			t.Errorf("the destroy's own calls wrote %+v", l)
		}
	}
}

// A --shell-host writes its line last before its shell, on the environment, and on a server
// named alone on none.
func TestShellHostLine(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	for _, c := range []struct{ address, env string }{{"@prod", "shop/prod"}, {"@devopsy@one:", ""}} {
		before := len(activityLines(t, host))
		if out, code := s.run([]string{"SHELL=/usr/bin/true"}, c.address, "--shell-host"); code != 0 {
			t.Fatalf("%s (%d):\n%s", c.address, code, out)
		}
		if ls := activityLines(t, host)[before:]; len(ls) != 1 || ls[0].Kind != activity.KindShellHost || ls[0].Phase != activity.PhaseExec || ls[0].Env != c.env {
			t.Errorf("%s: %+v", c.address, ls)
		}
	}
}

// Inside a door's request no line is written, whatever the deploy user's server holds: the
// door's side runs as the deploy user, and what it serves is the door's to write.
//
// Not parallel: it sets inDoor, and the environment for a server set up.
func TestNoLineInsideTheDoor(t *testing.T) {
	_, host := activityHost(t)
	home := t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	t.Setenv("DEVOPSY_HOME", home)
	t.Setenv(remote.HostRootEnv, host)
	if g := activityLog(); g.Path == "" {
		t.Fatalf("the control: no log outside the door: %+v", g)
	}
	inDoor = true
	t.Cleanup(func() { inDoor = false })
	if g := activityLog(); g.On() {
		t.Errorf("inside the door: %+v", g)
	}
}

// The --debug topics that print a variable's value write a read before they print: labels an
// imported value as the release holds it, imports the host's projects', both unmasked; env
// masked but with --show.
func TestDebugReads(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	current := filepath.Join(s.root, "shop", "prod", "current")
	write(t, filepath.Join(current, ".devopsy", "compose.yaml"), "services:\n  app:\n    image: x\n    labels:\n      devopsy.import.DB_PASS: db/PASS\n  db:\n    image: y\n", 0o644)
	envFile := remote.ReleaseFile(filepath.Join(current, ".devopsy"), remote.TargetEnvFile)
	write(t, envFile, readString(envFile)+"\n"+remote.ImportedMarker+"\nDB_PASS=s3cret-value\n", 0o600)
	for _, c := range []struct {
		args    []string
		printed string
		want    string
	}{
		{[]string{"--debug", "labels"}, "s3cret-value", "read labels - shown"},
		{[]string{"--debug", "imports"}, "", "read imports - shown"},
		{[]string{"--debug", "env", "--show"}, "", "read debug - shown"},
		{[]string{"--debug", "capabilities"}, "", ""},
	} {
		before := len(activityLines(t, host))
		out, err := onServer(s, host, current, nil, c.args...)
		if err != nil || !strings.Contains(out, c.printed) {
			t.Fatalf("%v (%v):\n%s", c.args, err, out)
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != c.want {
			t.Errorf("%v: %q, want %q", c.args, got, c.want)
		}
	}
}

// A compose word's verb comes from devopsy's own table of compose's verbs, never what Docker said
// before: on a server where nothing cached compose's commands yet (a first word typed through
// the hatch), exec still has its verb, and is counted.
func TestExecLineVerbWithNoComposeCache(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	before := len(activityLines(t, host))
	for range 3 {
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "--", "exec", "app", "true"); code != 0 {
			t.Fatalf("-- exec (%d):\n%s", code, out)
		}
	}
	if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != "compose exec app" {
		t.Errorf("three -- exec app true: %q, want one line, the rest counted", got)
	}
}

// A project user's compose word and shell ask the door for no line: they reach Docker through
// the door, which writes their facts; what else it execs is asked, and the deploy user's are
// written whatever their kind.
func TestExecWritesNoClaimOfTheDoorsFacts(t *testing.T) {
	t.Parallel()
	asks := activity.Log{Ask: func([]byte) error { return nil }}
	writes := activity.Log{Path: "/nowhere"}
	for _, k := range []string{activity.KindCompose, activity.KindShell} {
		if execWrites(asks, k) || !execWrites(writes, k) {
			t.Errorf("%s: a project user's asked %v, the deploy user's written %v", k, execWrites(asks, k), execWrites(writes, k))
		}
	}
	for _, k := range []string{activity.KindCommand, activity.KindCapability, activity.KindRead} {
		if !execWrites(asks, k) {
			t.Errorf("%s: a project user's asks none", k)
		}
	}
}
