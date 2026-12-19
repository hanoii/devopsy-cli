package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"golang.org/x/term"
)

// The lines devopsy writes for what it execs and reads on a target (internals/activity.md, "The
// nested marker" and "What devopsy runs"): a devopsy that runs under another (remote.NestedEnv)
// writes none, so a script's own compose calls and a project command's inner calls add nothing
// to the log, while what was typed at a target or in a host shell writes its line.

// nested is whether this devopsy runs under another: remote.NestedEnv in its environment as it
// started (takeNested), never a project's file, which loads after it.
var nested bool

// takeNested reads whether this devopsy is nested, first thing, from its process environment
// alone, then marks its own environment, so everything it starts or execs (a hook, a
// capability, a project command, compose) runs nested with no site doing anything. The caller's
// environment wins over a .env, a target's variables and the env capability's output, which
// load after it.
func takeNested() {
	nested = os.Getenv(remote.NestedEnv) != ""
	os.Setenv(remote.NestedEnv, "1")
}

// handNested is env for a devopsy this one starts with the operator's own words as its words (a
// step's devopsy: runStep, runInPlace): the nesting this devopsy found, not the one it set. A
// script's call is marked, so its step's devopsy is nested; a hidden flag typed at a target or
// in a host shell is not, and the words it runs write their lines.
func handNested(env []string) []string {
	if nested {
		return env
	}
	return slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, remote.NestedEnv+"=") })
}

// execLine writes what plan runs (cli.Plan.Did) as a line of the server's activity log, right
// before main execs it, past its start locks: nothing for a word that only reads or --dry-run
// (no Did), for a nested devopsy, outside a release, or where this server writes no log; the
// cheapest test first, since every compose word on a server passes here. A compose word's and a
// shell's services are the release's (releaseServices) among its words, its verb only where
// devopsy's table of compose's commands has it (cli.ComposeVerbs).
func execLine(plan *cli.Plan) {
	if plan.Did == nil || nested {
		return
	}
	d := plan.Did
	g, l, ok := placedLine(plan.Dir, d.Kind)
	if !ok || !execWrites(g, d.Kind) {
		return
	}
	switch d.Kind {
	case activity.KindCompose:
		if slices.Contains(cli.ComposeVerbs, d.Verb) {
			l.Verb = d.Verb
		}
		services := composeServicesOf(plan.Dir, d)
		l.Redirected = d.Redirected
		switch {
		case slices.Contains(oneServiceVerbs, d.Verb) && len(services) > 0:
			l.Service = services[0]
		default:
			l.SetChanged(services)
		}
	case activity.KindCommand, activity.KindCapability:
		if commandName.MatchString(d.Command) {
			l.Command = d.Command
		}
	case activity.KindShell:
		if s := releaseServices(plan.Dir, []string{d.Service}); len(s) > 0 {
			l.Service = s[0]
		}
		l.Interactive = d.Interactive
	case activity.KindRead:
		l.What, l.Shown = d.What, d.Shown
	}
	// A person at a terminal and a job with none are told apart, a read's key aside.
	if d.Kind != activity.KindRead {
		l.TTY = term.IsTerminal(int(os.Stdin.Fd()))
	}
	g.AppendCounted(l)
}

// execWrites says whether g takes a line of what devopsy execs of kind: all but a project
// user's compose word and shell (g asks the door, Log.Ask), which reach Docker through the door,
// whose facts are their lines.
func execWrites(g activity.Log, kind string) bool {
	return g.Ask == nil || kind != activity.KindCompose && kind != activity.KindShell
}

// goRead writes a read devopsy makes in Go (--env-trace, --debug env) as execLine writes its
// own: what printed, and whether values were shown unmasked; nothing nested, outside a
// release or with no log.
func goRead(projectDir, what string, shown bool) {
	if nested {
		return
	}
	g, l, ok := placedLine(projectDir, activity.KindRead)
	if !ok {
		return
	}
	l.What, l.Shown = what, shown
	g.AppendCounted(l)
}

// placedLine is a line of kind, its phase the registry's, on the release projectDir (a
// .devopsy/) runs in (releasePlace), with the log to write it to; false where none is written:
// outside a release, with no log here, or in a release that is none of this server's
// environments. The nesting is the caller's to test.
func placedLine(projectDir, kind string) (activity.Log, activity.Line, bool) {
	if projectDir == "" || !cli.InRelease(projectDir) {
		return activity.Log{}, activity.Line{}, false
	}
	g := activityLog()
	if !g.On() {
		return g, activity.Line{}, false
	}
	env, release := releasePlace(projectDir)
	if env == "" {
		return g, activity.Line{}, false
	}
	k, _ := activity.KindOf(kind)
	l := activityLine(kind, k.Phase)
	l.Env, l.Release = env, release
	return g, l, true
}

// releasePlace is the environment (its directory form) and the release a project directory (a
// release's .devopsy/, through current, releases/<id> or a link above) runs in, from its real
// path as remote.ReleaseFile reads it, never from a caller's directory: a command typed in a host
// shell runs from any directory of a release. Both "" outside one.
func releasePlace(projectDir string) (env, release string) {
	f := remote.ReleaseFile(projectDir, remote.TargetEnvFile)
	if f == "" {
		return "", ""
	}
	dir := filepath.Dir(f)
	if filepath.Base(filepath.Dir(dir)) != releasesDir {
		return "", ""
	}
	if env = envPathOf(filepath.Dir(filepath.Dir(dir))); env == "" {
		return "", ""
	}
	return env, filepath.Base(dir)
}

// releasesDir is where an environment keeps its releases, each by id.
const releasesDir = "releases"

// oneServiceVerbs are compose's words on one service: the first word past their flags is it,
// what follows its command or a path, never read for a service.
var oneServiceVerbs = []string{"exec", "run", "attach", "export", "commit", "cp"}

// commandName is a project command's name, or a capability's name and action, as a line keeps
// it: a name off it is dropped, the line still written.
var commandName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}( [A-Za-z0-9_][A-Za-z0-9._-]{0,99})?$`)

// composeServicesOf are the services of the release at projectDir that a compose word d names
// among its words past its flags and their values (cli.ReadCompose, Did.Operands): for exec,
// run, attach, export and commit the first alone, for cp the service of its service:path words, for
// scale the part before =; none when compose's flags before the verb point it elsewhere
// (d.Redirected), the services being no longer this release's.
func composeServicesOf(projectDir string, d *cli.Did) []string {
	if len(d.Redirected) > 0 {
		return nil
	}
	var names []string
	for _, a := range d.Operands {
		switch d.Verb {
		case "cp":
			n, _, ok := strings.Cut(a, ":")
			if !ok {
				continue
			}
			a = n
		case "scale":
			a, _, _ = strings.Cut(a, "=")
		}
		names = append(names, a)
		if slices.Contains(oneServiceVerbs, d.Verb) && d.Verb != "cp" {
			break
		}
	}
	return releaseServices(projectDir, names)
}

// releaseServices are the names among names that are services of the release at projectDir
// (cli.Services), each once, in order: the one filter of a word typed as a service, so a line
// never keeps a word that names none.
func releaseServices(projectDir string, names []string) []string {
	known := cli.Services(projectDir)
	var services []string
	for _, n := range names {
		if slices.Contains(known, n) && !slices.Contains(services, n) {
			services = append(services, n)
		}
	}
	return services
}

// forwardLine writes a forward's line, a relay into service's network on port, counted as
// access is: written nested too, since --forward's own script runs this marked.
func forwardLine(cwd, service string, port int) {
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return
	}
	g, l, ok := placedLine(projectDir, activity.KindForward)
	if !ok {
		return
	}
	setService(&l, service)
	l.Port = port
	g.AppendCounted(l)
}

// destroyLine writes that a destroy typed in place in a release started (destroyData, reached
// by a --destroy typed with no target and by a typed --destroy-data): none nested, since a
// destroy's own script calls --destroy-data marked, as its operation writes its own lines.
func destroyLine(projectDir string) {
	if nested {
		return
	}
	if g, l, ok := placedLine(projectDir, activity.KindDestroyInPlace); ok {
		g.Append(l)
	}
}
