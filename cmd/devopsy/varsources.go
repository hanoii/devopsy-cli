package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runEnvTrace is the hidden cli.EnvTraceFlag [<KEY>...], run by --vars'
// scripts in a release or a plain directory on a server: the variables
// as devopsy's commands there get them, each with its definitions by
// level (cli.EnvTrace), as one line of JSON on stdout.
func runEnvTrace(cwd string, args []string) int {
	for _, a := range args {
		if !remote.VarNameRe.MatchString(a) {
			return usage(nil, cli.UsageError{Flag: cli.EnvTraceFlag, Word: a, Usage: cli.EnvTraceFlag + " [<KEY>...]"})
		}
	}
	out, err := cli.EnvTrace(cwd, os.Environ(), args)
	if err != nil {
		return failErr(err)
	}
	// Typed at a target, a read of every definition unmasked; the --vars scripts' own calls are
	// nested and write none.
	if projectDir, err := cli.FindProjectDir(cwd); err == nil {
		goRead(projectDir, activity.ReadTrace, true)
	}
	fmt.Println(string(out))
	return 0
}

// varsGet is --vars get's value of k and the definition it comes from, its level and, for a
// value the release has from the config, where the config sets it: the
// environment's trace when it has one (what its commands get), else its
// files nearest first (before its first release): its own, its inherited
// variables, the instance's and the project's.
func varsGet(k string, own map[string]string, read remote.VarsOutput, trace *cli.EnvTraced) (value string, from cli.EnvTracedDef, ok bool) {
	if trace != nil {
		if defs := trace.Lookup(k); len(defs) > 0 {
			return string(defs[0].Value), defs[0], true
		}
		return "", from, false
	}
	if v, ok := own[k]; ok {
		return v, cli.EnvTracedDef{Level: cli.LevelEnv}, true
	}
	for _, l := range []string{cli.LevelInherit, cli.LevelInstance, cli.LevelProject} {
		content, ok := read.Files[l]
		if !ok {
			continue
		}
		vars, err := dotenv.UnmarshalWithLookup(content, func(string) (string, bool) { return "", false })
		if err != nil {
			continue
		}
		if v, ok := vars[k]; ok {
			return v, cli.EnvTracedDef{Level: l}, true
		}
	}
	return "", from, false
}

// ownFile is how messages name the environment's own variables file:
// shared/.env, or a plain directory's .devopsy/.env.
func ownFile(path string) string {
	if strings.HasSuffix(path, "/"+cli.ProjectDirName+"/.env") {
		return cli.ProjectDirName + "/.env"
	}
	return "shared/.env"
}

// traceParent is the parent a trace names, "" without one.
func traceParent(trace *cli.EnvTraced) string {
	if trace == nil {
		return ""
	}
	return trace.Parent
}

// sayLevels says, after a --vars set or unset (flag's level, nil for the
// environment's own file), what the change means against the other
// places that define its keys, from the traces the script printed (by
// environment directory, remote.ParseVarsTraces). A set over another
// value: a warning naming the value it overrides now, with the unset
// that brings it back. A set that something nearer hides: a warning per
// environment naming everything that overrides it (cli.HiddenValue). An unset of the environment's own: the value it has
// now, if any. Never a value: names and levels only.
func sayLevels(t *remote.Target, level *remote.Level, verb string, keys []string, own string, traces map[string]string) {
	ours, oursSays := cli.LevelEnv, own
	if level != nil {
		ours, oursSays = level.Name, "the "+level.Name+"'s .env"
	}
	flag := cli.VarsFlag(ours)
	// The target itself by its address as typed; another environment under the level by its
	// server and path, which no one typed.
	addr := func(dir string) string {
		switch {
		case dir == "" || level != nil && level.Dir+"/"+dir == t.Path:
			return targetRef(t)
		case level != nil && level.Name == "instance":
			return t.Host + ":" + filepath.Base(level.Dir) + "/" + dir
		}
		return t.Host + ":" + dir
	}
	dirs := make([]string, 0, len(traces))
	parsed := map[string]cli.EnvTraced{}
	for dir, line := range traces {
		tr, err := cli.ParseEnvTrace([]byte(line))
		if err != nil {
			continue
		}
		dirs = append(dirs, dir)
		parsed[dir] = tr
	}
	sort.Strings(dirs)
	for _, k := range keys {
		if verb == "unset" {
			if level != nil {
				continue
			}
			for _, dir := range dirs {
				if defs := parsed[dir].Lookup(k); len(defs) > 0 {
					report.Info(fmt.Sprintf("%s now has the value %s", k, cli.LevelSays(defs[0], own, parsed[dir].Parent)))
				}
			}
			continue
		}
		type overridden struct{ addr, says string }
		var over []overridden
		for _, dir := range dirs {
			tr := parsed[dir]
			defs := tr.Lookup(k)
			i := slices.IndexFunc(defs, func(d cli.EnvTracedDef) bool { return d.Level == ours })
			switch {
			case i > 0:
				// The environment's own file, where a value of the environment's goes over an
				// inherited one, when that file does not set it already: this set's own hint,
				// before how the inherited value goes.
				nearer := defs[:i]
				hides := func(l string) bool {
					return slices.ContainsFunc(nearer, func(d cli.EnvTracedDef) bool { return d.Level == l })
				}
				msg, hints := cli.HiddenValue(k, oursSays, "@"+addr(dir), report.Cmd("devopsy @"+addr(dir)+" --inherit"), nearer, own, tr.Parent)
				if hides(cli.LevelInherit) && !hides(cli.LevelEnv) {
					hints = append([]report.Remedy{report.Hint("to set it there instead, over the inherited value:", "devopsy @"+addr(dir)+" --vars set "+k)}, hints...)
				}
				report.Say(report.WarnLevel, msg, nil, hints...)
			case i == 0 && len(defs) > 1:
				over = append(over, overridden{addr(dir), cli.LevelSays(defs[1], own, tr.Parent)})
			}
		}
		unset := "devopsy @" + targetRef(t) + " " + flag + " unset " + k
		switch {
		case len(over) == 0:
		case level == nil:
			report.Say(report.WarnLevel, fmt.Sprintf("%s overrides the value %s", k, over[0].says), nil, report.Hint("to use that value again:", unset))
		case len(over) == 1:
			report.Say(report.WarnLevel, fmt.Sprintf("%s in %s overrides, on @%s, the value %s", k, oursSays, over[0].addr, over[0].says), nil, report.Hint("to use that value again:", unset))
		default:
			details := []string{"the values it overrides:"}
			for _, o := range over {
				details = append(details, fmt.Sprintf("@%s: the value %s", o.addr, o.says))
			}
			report.Say(report.WarnLevel, fmt.Sprintf("%s in %s overrides another value on %d environments", k, oursSays, len(over)), details, report.Hint("to use those values again:", unset))
		}
	}
}
