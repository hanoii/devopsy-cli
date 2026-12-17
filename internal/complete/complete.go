// Package complete computes shell completion candidates for devopsy, and
// holds the shell scripts that ask for them.
//
// The scripts run `devopsy --complete <words...>`, with every word after
// `devopsy` up to the one being completed (empty when it is new). devopsy
// prints one candidate per line, `value<TAB>description`, then a last line
// `:<directive>`. This is cobra's protocol, so docker compose's own
// completion (`docker __complete compose ...`, docker's CLI is cobra) passes
// through unchanged: it knows compose's commands, flags and the project's
// services. devopsy adds a third field, the group, to its own candidates
// and compose's, so shells that can show it set them apart.
//
// Rules: internals/other.md.
package complete

import (
	"embed"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Flag is the hidden flag the scripts call.
const Flag = "--complete"

// Directives, as in cobra.
const (
	DirectiveNoSpace    = 2 // do not add a space after the completion
	DirectiveNoFileComp = 4 // do not fall back to file names
)

// Candidate is one completion.
type Candidate struct {
	Value, Description string
	// Group tells candidates apart, for shells that can show it:
	// GroupTarget, GroupUserTarget, GroupServer, GroupProject,
	// GroupDevopsy, GroupCompose. Plain values,
	// like shell names, have none.
	Group string
}

// Groups, printed as a third field after the description.
const (
	GroupTarget = "target"
	// GroupUserTarget is a target from the user-level config.yaml.
	GroupUserTarget = "user-target"
	// GroupServer is a host from ~/.ssh/config, as @<host>:.
	GroupServer  = "server"
	GroupProject = "project"
	GroupDevopsy = "devopsy"
	// GroupCompose marks the delegate's candidates.
	GroupCompose = "compose"
)

// Result is what to offer. When Delegate is set, the caller also runs it and
// adds its candidates; its directive wins.
type Result struct {
	Candidates []Candidate
	Directive  int
	// Delegate is a `docker __complete compose ...` command, with the
	// project's environment.
	Delegate *cli.Plan
}

//go:embed scripts
var scripts embed.FS

// Shells lists the shells Script supports.
var Shells = []string{"bash", "fish", "zsh"}

// Script returns the completion script for shell, or "" if not supported.
func Script(shell string) string {
	data, err := scripts.ReadFile("scripts/devopsy." + shell)
	if err != nil {
		return ""
	}
	return string(data)
}

// builtins are the flags devopsy takes without a target, remoteCommands
// those after @<target>: cli.Flags, so help and completion agree.
var builtins, remoteCommands = candidates(cli.LocalFlags()), candidates(cli.RemoteFlags())

func candidates(flags []cli.Flag) []Candidate {
	var out []Candidate
	for _, f := range flags {
		out = append(out, Candidate{f.Name, f.Desc, GroupDevopsy})
	}
	return out
}

// Complete returns the candidates for words, the arguments after `devopsy`,
// the last being the word completed.
func Complete(cwd string, words []string, environ []string) Result {
	if len(words) == 0 {
		words = []string{""}
	}
	// -v or -vv, and --ssh-option with its value, go before everything
	// else, in any order, as devopsy takes them (cmd/devopsy's run).
	for len(words) > 1 {
		if words[0] == "-v" || words[0] == "-vv" {
			words = words[1:]
		} else if words[0] == cli.SSHOptionFlag && len(words) > 2 {
			words = words[2:]
		} else {
			break
		}
	}
	projectDir, _ := cli.FindProjectDir(cwd)
	cur := words[len(words)-1]

	if len(words) == 1 {
		// Targets first, then project commands, devopsy's flags and, from
		// the delegate, compose's.
		r := Result{Candidates: addresses(projectDir, cur, true)}
		r.Candidates = append(r.Candidates, projectCommands(projectDir, false)...)
		if strings.HasPrefix(cur, "-") {
			r.Candidates = append(r.Candidates, builtins...)
		}
		r = filter(r, cur)
		if !strings.HasPrefix(cur, "@") {
			r.Delegate = composeDelegate(cwd, projectDir, words, environ)
		}
		r.Directive = DirectiveNoFileComp | serversOnly(r)
		return r
	}
	if strings.HasPrefix(words[0], "@") {
		return completeRemote(cwd, projectDir, strings.TrimPrefix(words[0], "@"), words[1:], environ)
	}
	return withHelp(words, completeLocal(cwd, projectDir, words, environ))
}

// completeLocal completes the words of a flag, or a command, without an address.
func completeLocal(cwd, projectDir string, words []string, environ []string) Result {
	cur := words[len(words)-1]
	given := words[1 : len(words)-1]
	none := Result{Directive: DirectiveNoFileComp}
	switch first := words[0]; {
	case first == "--ssh-keys-generate":
		// A name and --out's file are the user's to type; --for adds the key to a server, only
		// after an address.
		if after(given, "--out") || !strings.HasPrefix(cur, "-") {
			return none
		}
		return options(given, cur, restrictedCandidate, outCandidate)
	case first == howto.Flag:
		r := Result{Directive: DirectiveNoFileComp}
		switch {
		case len(words) == 2 && strings.HasPrefix(cur, "-"):
			r.Candidates = []Candidate{{howto.AllFlag, "every topic, with a table of contents", GroupDevopsy}}
		case len(words) == 2:
			for _, t := range howto.Topics {
				r.Candidates = append(r.Candidates, Candidate{string(t.Name), t.Summary, GroupDevopsy})
			}
		}
		return filter(r, cur)
	case first == "--shell":
		if len(words) == 2 && !strings.HasPrefix(cur, "-") {
			return shellServices(projectDir, cur)
		}
		return none
	case first == "--debug":
		r := Result{Directive: DirectiveNoFileComp}
		switch {
		case len(words) == 2:
			for _, t := range []string{"environments", "env", "capabilities", "labels", "imports", "schema"} {
				r.Candidates = append(r.Candidates, Candidate{Value: t})
			}
		case words[1] == "env" && strings.HasPrefix(cur, "-"):
			return options(given, cur, showCandidate)
		case len(words) == 3 && words[1] == "environments":
			for _, t := range remote.Targets(projectDir) {
				r.Candidates = append(r.Candidates, Candidate{Value: t.Name})
			}
		}
		return filter(r, cur)
	case first == "--env":
		return flagsOnly(given, cur, showCandidate)
	case first == "--status" || first == "--server-info":
		return reportFlags(given, cur)
	case first == "--activity":
		return activityWords(words, cur)
	case first == "--export" || first == "--import":
		return dataFlags(projectDir, words, cur, false)
	case first == "--destroy":
		return flagsOnly(given, cur, Candidate{"--yes", "do not ask first", GroupDevopsy})
	case first == "--probe":
		// --ip's address and the hosts are the user's to type.
		if after(given, "--ip") || !strings.HasPrefix(cur, "-") {
			return none
		}
		return options(given, cur, Candidate{"--ip", "the server's address, which each host should point at", GroupDevopsy})
	case first == "--ai-skill":
		list := []Candidate{{"--stub", "the short form, which sends the agent to this command", GroupDevopsy},
			{"install", "write it into the project, for its agents", GroupDevopsy}}
		if slices.Contains(given, "install") {
			list = append(list, Candidate{"--global", "under $HOME instead of the project", GroupDevopsy})
		}
		return flagsOnly(given, cur, list...)
	case first == "--completion":
		if len(words) == 2 {
			r := Result{Directive: DirectiveNoFileComp}
			for _, s := range Shells {
				r.Candidates = append(r.Candidates, Candidate{Value: s})
			}
			return filter(r, cur)
		}
		return none
	case first == "--":
		// Compose's, whatever the project's commands are.
		return Result{Delegate: composeDelegate(cwd, projectDir, words[1:], environ)}
	case strings.HasPrefix(first, "-"):
		return none
	}
	return completeCommand(cwd, projectDir, words, environ)
}

// dataFlags completes --export and --import: a service, which
// completion leaves to the user (its label may come from a variable only
// compose resolves), then --yes for --import, and on a target
// (onTarget) --resolved and --accept-image (a service).
func dataFlags(projectDir string, words []string, cur string, onTarget bool) Result {
	given := words[1 : len(words)-1]
	if onTarget && words[0] == "--import" && after(given, "--accept-image") {
		return shellServices(projectDir, cur)
	}
	var list []Candidate
	if words[0] == "--import" {
		list = append(list, Candidate{"--yes", "on a target, do not ask for the environment's name", GroupDevopsy})
		if onTarget {
			list = append(list, Candidate{"--resolved", "accept the data an import that did not complete left, start what it kept down", GroupDevopsy},
				Candidate{"--accept-image", "run a database's own image on the imported data, its history over", GroupDevopsy})
		}
	}
	return options(given, cur, list...)
}

// options offers those of list not given yet (given: the flag's words before the one typed),
// as typed so far: each once.
func options(given []string, cur string, list ...Candidate) Result {
	r := Result{Directive: DirectiveNoFileComp}
	for _, c := range list {
		if !slices.Contains(given, c.Value) {
			r.Candidates = append(r.Candidates, c)
		}
	}
	return filter(r, cur)
}

// after says the last word given is one of flags: the word typed is that flag's value, the
// user's to type or a list of its own.
func after(given []string, flags ...string) bool {
	return len(given) > 0 && slices.Contains(flags, given[len(given)-1])
}

// flagsOnly is options while every word given is one of list, else nothing: a flag whose words
// are those alone.
func flagsOnly(given []string, cur string, list ...Candidate) Result {
	for _, w := range given {
		if !slices.ContainsFunc(list, func(c Candidate) bool { return c.Value == w }) {
			return Result{Directive: DirectiveNoFileComp}
		}
	}
	return options(given, cur, list...)
}

// withHelp adds --help right after a flag that has help (words: the flag, then the word
// typed), when that word starts with - or devopsy's own words (GroupDevopsy) are offered there,
// not values alone (a service, a shell): `devopsy <flag> --help` prints its help, and --help is
// offered nowhere else, so every branch leaves it out.
func withHelp(words []string, r Result) Result {
	cur := words[len(words)-1]
	if len(words) != 2 || cli.RemoteCommandHelp[words[0]] == "" || r.Delegate != nil || !strings.HasPrefix(helpCandidate.Value, cur) {
		return r
	}
	if !strings.HasPrefix(cur, "-") && !slices.ContainsFunc(r.Candidates, func(c Candidate) bool { return c.Group == GroupDevopsy }) {
		return r
	}
	if !slices.ContainsFunc(r.Candidates, func(c Candidate) bool { return c.Value == helpCandidate.Value }) {
		r.Candidates = append(r.Candidates, helpCandidate)
	}
	r.Directive = r.Directive&^DirectiveNoSpace | DirectiveNoFileComp
	return r
}

// helpCandidate is a flag's --help, right after it (withHelp).
var helpCandidate = Candidate{"--help", "what it runs, and how", GroupDevopsy}

// jsonCandidate is the reports' --json (--status's, --server-info's,
// --activity's), without a target and with one.
var jsonCandidate = Candidate{"--json", "the same as JSON, for scripts and agents", GroupDevopsy}

// bordersCandidate is the reports' and lists' --borders: --status's,
// --server-info's, --releases' and --snapshots'.
var bordersCandidate = Candidate{"--borders", "the same in boxes", GroupDevopsy}

// noBordersCandidate is the same commands' --no-borders.
var noBordersCandidate = Candidate{"--no-borders", "the same without boxes, whatever the config says", GroupDevopsy}

// showCandidate is --env's and --debug env's --show.
var showCandidate = Candidate{"--show", "secrets too", GroupDevopsy}

// outCandidate is --ssh-keys-generate's --out.
var outCandidate = Candidate{"--out", "where the private key goes", GroupDevopsy}

// reportFlags completes --status's and --server-info's words: one of --json, --borders and
// --no-borders.
func reportFlags(given []string, cur string) Result {
	if len(given) > 0 {
		return Result{Directive: DirectiveNoFileComp}
	}
	return options(given, cur, jsonCandidate, bordersCandidate, noBordersCandidate)
}

// completeCommand completes `<command> [<args>...]`, run without a target
// or on a server: a project command's arguments are file names, anything
// else is compose's.
func completeCommand(cwd, projectDir string, words []string, environ []string) Result {
	if len(words) == 1 {
		r := filter(Result{Candidates: projectCommands(projectDir, false)}, words[0])
		r.Delegate = composeDelegate(cwd, projectDir, words, environ)
		r.Directive = DirectiveNoFileComp
		return r
	}
	if projectDir != "" && isCommand(projectDir, words[0]) {
		return Result{}
	}
	return Result{Delegate: composeDelegate(cwd, projectDir, words, environ)}
}

// completeRemote completes the words after `@<address>`.
func completeRemote(cwd, projectDir, name string, words []string, environ []string) Result {
	var target *remote.Target
	// An address's environment is its last part; a bare name can be an alias.
	env := name[strings.LastIndexAny(name, ":/")+1:]
	for _, t := range remote.Targets(projectDir) {
		if t.Name == name || (!t.User && t.Name == env) {
			target = t
		}
	}
	// An alias is not this project: its commands and services are its
	// source's, when it names one, else unknown.
	user := target != nil && target.User
	if user {
		projectDir = ""
		if src := target.SourceDir(); src != "" {
			if dir, err := cli.FindProjectDir(src); err == nil && filepath.Dir(dir) == filepath.Clean(src) {
				projectDir, cwd = dir, src
			}
		}
	}
	cur := words[len(words)-1]

	if len(words) == 1 {
		r := Result{Candidates: projectCommands(projectDir, true)}
		// --vars-instance only for a project with instances.
		var p *remote.Project
		if projectDir != "" {
			p, _ = remote.LoadProject(projectDir)
		}
		for _, c := range remoteCommands {
			if c.Value == "--vars-instance" && (p == nil || !p.Instances) {
				continue
			}
			if strings.HasPrefix(c.Value, "-") == strings.HasPrefix(cur, "-") {
				r.Candidates = append(r.Candidates, c)
			}
		}
		r = filter(r, cur)
		if !strings.HasPrefix(cur, "-") {
			r.Delegate = composeDelegate(cwd, projectDir, words, environ)
		}
		r.Directive = DirectiveNoFileComp
		return r
	}
	return withHelp(words, remoteWords(cwd, projectDir, words, user, environ))
}

// remoteWords completes the words of a flag, or a command, after an address; user says the
// address is an alias, whose values never come from the project's .env.
func remoteWords(cwd, projectDir string, words []string, user bool, environ []string) Result {
	cur := words[len(words)-1]
	given := words[1 : len(words)-1]
	none := Result{Directive: DirectiveNoFileComp}
	switch words[0] {
	case "--release", "--release-sync", "--release-no-sync", "--rollback":
		// It takes no command: its steps are in config.yaml.
		if after(given, "--accept-image") {
			return shellServices(projectDir, cur)
		}
		for i := 0; i < len(given); i++ {
			switch given[i] {
			case "--accept-image":
				i++ // its value
			case "--yes", "-y":
			default:
				return none
			}
		}
		yes := Candidate{"--yes", "create a new instance, or replace a child's data, without asking", GroupDevopsy}
		if words[0] == "--rollback" {
			yes.Description = "accepted for scripts: a rollback never asks"
		}
		return options(given, cur, Candidate{"--accept-image", "run a database's image its data never ran, or moved past", GroupDevopsy}, yes)
	case "--destroy":
		return flagsOnly(given, cur, Candidate{"--yes", "do not ask for the environment's name", GroupDevopsy},
			Candidate{"--purge", "the project's and instance's .env too, once no environment is left", GroupDevopsy})
	case "--status", "--server-info":
		return reportFlags(given, cur)
	case "--activity":
		return activityWords(words, cur)
	case "--server-setup":
		// --root takes a directory on the server, which nothing here can list.
		if after(given, "--root") {
			return none
		} else if i := slices.Index(given, "--root"); i >= 0 {
			given = slices.Delete(slices.Clone(given), i+1, i+2)
		}
		return flagsOnly(given, cur, Candidate{"--yes", "keep what someone changed, restart Docker only with no container running", GroupDevopsy},
			Candidate{"--root", "where releases live: a directory, named as releases: root", GroupDevopsy})
	case "--gc":
		return flagsOnly(given, cur, Candidate{"--dry-run", "list what it would remove, ask nothing", GroupDevopsy}, Candidate{"--yes", "remove without asking", GroupDevopsy})
	case "--reboot":
		return flagsOnly(given, cur, Candidate{"--yes", "reboot without asking for the hostname", GroupDevopsy})
	case "--project-users":
		switch {
		case len(words) == 2:
			return filter(Result{Candidates: []Candidate{
				{"list", "the project users", GroupDevopsy},
				{"add", "make a project's user", GroupDevopsy},
				{"remove", "drop a project user's keys, or all it holds", GroupDevopsy},
				{"setup", "set the server up for project users", GroupDevopsy}}, Directive: DirectiveNoFileComp}, cur)
		case words[1] == "setup" && strings.HasPrefix(cur, "-"):
			return options(given, cur, Candidate{"--yes", "apply what is missing without asking", GroupDevopsy})
		// remove <project> [--destroy [--yes]], in that order.
		case words[1] == "remove" && len(given) == 2:
			return options(given, cur, Candidate{"--destroy", "then everything it holds, its Unix user included", GroupDevopsy})
		case words[1] == "remove" && len(given) == 3 && given[2] == "--destroy":
			return options(given, cur, Candidate{"--yes", "do not ask for the project's name", GroupDevopsy})
		}
		return none
	case "--ssh-keys-generate":
		// A name, --for's project and --out's file are the user's to type.
		if after(given, "--for", "--out") || !strings.HasPrefix(cur, "-") {
			return none
		}
		return options(given, cur, forCandidate, restrictedCandidate, outCandidate)
	case "--ssh-keys":
		// --for <project> goes anywhere, its project the user's to type.
		forGiven := slices.Contains(given, "--for")
		if after(given, "--for") {
			return none
		} else if i := slices.Index(given, "--for"); i >= 0 {
			given = slices.Delete(slices.Clone(given), i, i+2)
		}
		switch {
		case len(given) == 0 && strings.HasPrefix(cur, "-"):
			if forGiven {
				return none
			}
			return options(given, cur, forCandidate)
		case len(given) == 0:
			return filter(Result{Candidates: []Candidate{{"list", "the authorized keys", GroupDevopsy}, {"add", "authorize a public key file", GroupDevopsy}, {"remove", "remove a key by fingerprint or comment, or a line by its id", GroupDevopsy}}, Directive: DirectiveNoFileComp}, cur)
		case given[0] == "add" && len(given) == 1 && !strings.HasPrefix(cur, "-"):
			return Result{} // a file
		case given[0] == "add" && strings.HasPrefix(cur, "-"):
			return options(given, cur, restrictedCandidate)
		}
		return none
	case "--releases":
		// Ids are the server's: never offered.
		if len(words) == 2 {
			return filter(Result{Candidates: []Candidate{{"remove", "remove releases and the images only they hold", GroupDevopsy}, bordersCandidate, noBordersCandidate}, Directive: DirectiveNoFileComp}, cur)
		}
		if words[1] == "remove" {
			return options(given, cur, Candidate{"failed", "every failed release", GroupDevopsy}, Candidate{"--yes", "do not ask first", GroupDevopsy})
		}
		return none
	case "--snapshots":
		// Ids are the server's: never offered.
		if len(words) == 2 {
			return filter(Result{Candidates: []Candidate{
				{"restore", "bring a snapshot back: data, code, images", GroupDevopsy},
				{"remove", "remove snapshots and the images only they hold", GroupDevopsy},
				{"export", "a snapshot to stdout, one tar", GroupDevopsy},
				{"import", "a snapshot from stdin", GroupDevopsy}, bordersCandidate, noBordersCandidate}, Directive: DirectiveNoFileComp}, cur)
		}
		switch words[1] {
		case "restore":
			// --accept-image, which takes services, only with --no-code.
			if after(given, "--accept-image") {
				return shellServices(projectDir, cur)
			}
			list := []Candidate{{"--no-code", "the data alone, under the current release", GroupDevopsy}}
			if slices.Contains(given, "--no-code") {
				list = append(list, Candidate{"--accept-image", "run a database's image its data never ran, or moved past", GroupDevopsy})
			}
			list = append(list, Candidate{"--with-env", "its shared/.env too", GroupDevopsy}, Candidate{"--yes", "do not ask first", GroupDevopsy})
			return options(given, cur, list...)
		case "remove":
			return options(given, cur, Candidate{"--yes", "do not ask first", GroupDevopsy})
		}
		return none
	case "--sync", "--reset":
		if after(given, "--accept-image") {
			return shellServices(projectDir, cur)
		}
		return options(given, cur, Candidate{"--accept-image", "run a database's own image on the copy, its history over", GroupDevopsy},
			Candidate{"--yes", "do not ask for the environment's name", GroupDevopsy})
	case "--vars", "--vars-instance", "--vars-project":
		r := Result{Directive: DirectiveNoFileComp}
		switch {
		case len(words) == 2 && strings.HasPrefix(cur, "-"):
			r.Candidates = []Candidate{showCandidate}
		case len(words) == 2:
			r.Candidates = []Candidate{{"get", "one value", GroupDevopsy}, {"set", "set variables", GroupDevopsy}, {"unset", "remove variables", GroupDevopsy}}
		case words[1] == "set" && strings.HasPrefix(cur, "-"):
			return options(given, cur, Candidate{"--show", "echo what you type at the prompt", GroupDevopsy})
		case words[1] == "set" && projectDir != "" && !user:
			// A user-level target never takes values from a project's .env.
			// The keys of the project's .env: what set copies from.
			for _, k := range dotenvKeys(filepath.Join(projectDir, ".env"), words[2:len(words)-1]) {
				r.Candidates = append(r.Candidates, Candidate{Value: k})
			}
		}
		return filter(r, cur)
	case "--shell":
		if len(words) == 2 && !strings.HasPrefix(cur, "-") {
			return shellServices(projectDir, cur)
		}
		return none
	case "--forward":
		// The service, then its port, which is the user's to type: <service>:<port>.
		if len(words) == 2 && !strings.Contains(cur, ":") {
			r := shellServices(projectDir, cur)
			for i := range r.Candidates {
				r.Candidates[i].Value += ":"
			}
			r.Directive |= DirectiveNoSpace
			return r
		}
		return none
	case "--debug":
		// The topics about the release and the host; environments and
		// schema are about local config.
		if len(words) == 2 {
			r := Result{Directive: DirectiveNoFileComp}
			for _, t := range []string{"env", "capabilities", "labels", "imports"} {
				r.Candidates = append(r.Candidates, Candidate{Value: t})
			}
			return filter(r, cur)
		}
		if words[1] == "env" && strings.HasPrefix(cur, "-") {
			return options(given, cur, showCandidate)
		}
		return none
	case "--env":
		return flagsOnly(given, cur, showCandidate)
	case "--export", "--import":
		return dataFlags(projectDir, words, cur, true)
	case "--shell-host":
		return flagsOnly(given, cur, Candidate{"--root", "as root, in its home", GroupDevopsy})
	case "-h":
		return none
	case "--":
		return Result{Delegate: composeDelegate(cwd, projectDir, words[1:], environ)}
	}
	// devopsy's other flags take nothing completion lists (--log's id, --upgrade's version);
	// any other word is a command.
	if slices.ContainsFunc(remoteCommands, func(c Candidate) bool { return c.Value == words[0] }) {
		return none
	}
	return completeCommand(cwd, projectDir, words, environ)
}

// forCandidate is --ssh-keys' and --ssh-keys-generate's --for.
var forCandidate = Candidate{"--for", "a project user's key", GroupDevopsy}

// restrictedCandidate is the same flags' --restricted.
var restrictedCandidate = Candidate{"--restricted", "a machine's key, like CI's", GroupDevopsy}

// shellServices completes --shell's service from the local compose files.
func shellServices(projectDir, cur string) Result {
	r := Result{Directive: DirectiveNoFileComp}
	for _, s := range cli.Services(projectDir) {
		r.Candidates = append(r.Candidates, Candidate{Value: s})
	}
	return filter(r, cur)
}

// composeDelegate asks docker compose to complete words, with the project's
// files and environment, or bare outside a project.
func composeDelegate(cwd, projectDir string, words []string, environ []string) *cli.Plan {
	if projectDir != "" {
		if plan, err := cli.Compose(cwd, words, environ); err == nil {
			plan.Args = append([]string{"docker", "__complete"}, plan.Args[1:]...)
			return plan
		}
	}
	return &cli.Plan{Path: "docker", Args: append([]string{"docker", "__complete", "compose"}, words...), Env: environ}
}

func targetDescription(t *remote.Target) string {
	if t.User {
		return t.Address + " (alias)"
	}
	if t.Host != "" {
		return "environment, on " + t.Host
	}
	return "environment"
}

// projectCommands are the commands that run without a target, or on one.
func projectCommands(projectDir string, addressed bool) []Candidate {
	if projectDir == "" {
		return nil
	}
	var out []Candidate
	for _, c := range cli.CustomCommands(projectDir) {
		if !cli.CommandOffered(projectDir, c, addressed) {
			continue
		}
		out = append(out, Candidate{c, cli.CommandDescription(filepath.Join(projectDir, "commands", c)), GroupProject})
	}
	return out
}

func isCommand(projectDir, name string) bool {
	return slices.Contains(cli.CustomCommands(projectDir), name)
}

// dotenvKeys lists the keys of a .env file, without parsing values, except
// those in skip.
func dotenvKeys(file string, skip []string) []string {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var keys []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		k, _, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.HasPrefix(k, "#") || strings.ContainsAny(k, " \t\"'") {
			continue
		}
		if !slices.Contains(skip, k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// filter keeps the candidates starting with prefix.
func filter(r Result, prefix string) Result {
	var out []Candidate
	for _, c := range r.Candidates {
		if strings.HasPrefix(c.Value, prefix) {
			out = append(out, c)
		}
	}
	r.Candidates = out
	return r
}

// addresses offers addresses for cur, always with their @ (devopsy also
// takes one without it where an address is a flag's value): the project's
// environments, the user's aliases when aliases is set, and once an @ is
// typed the servers in ~/.ssh/config as @<host>:, or @<user>@<host>: past
// a user, which starts any address. Past a server or an instance, the
// environments after it.
func addresses(projectDir, cur string, aliases bool) []Candidate {
	var out []Candidate
	if i := strings.LastIndexAny(cur, ":/"); strings.HasPrefix(cur, "@") && i >= 0 {
		for _, t := range remote.Targets(projectDir) {
			if !t.User {
				out = append(out, Candidate{cur[:i+1] + t.Name, targetDescription(t), GroupTarget})
			}
		}
		return out
	}
	if cur != "" && !strings.HasPrefix(cur, "@") {
		return nil
	}
	// A server's user (@<user>@) keeps its place before the host.
	if i := strings.LastIndex(cur, "@"); i > 0 {
		for _, h := range sshHosts() {
			out = append(out, Candidate{cur[:i+1] + h + ":", "server, ~/.ssh/config", GroupServer})
		}
		return out
	}
	// Environments before aliases (Targets' order).
	for _, t := range remote.Targets(projectDir) {
		group := GroupTarget
		if t.User {
			if !aliases {
				continue
			}
			group = GroupUserTarget
		}
		out = append(out, Candidate{"@" + t.Name, targetDescription(t), group})
	}
	if cur != "" {
		for _, h := range sshHosts() {
			out = append(out, Candidate{"@" + h + ":", "server, ~/.ssh/config", GroupServer})
		}
	}
	return out
}

// serversOnly is DirectiveNoSpace when every candidate left is a server
// (@<host>:), which an environment follows without a space.
func serversOnly(r Result) int {
	if len(r.Candidates) > 0 && !slices.ContainsFunc(r.Candidates, func(c Candidate) bool { return !strings.HasSuffix(c.Value, ":") }) {
		return DirectiveNoSpace
	}
	return 0
}

// activityWords completes --activity's words (words from the flag on, cur the word typed):
// nothing after --since, whose age nothing lists, else --since, --follow, then --json or one of
// the borders' flags, each once.
func activityWords(words []string, cur string) Result {
	given := words[1 : len(words)-1]
	if after(given, "--since") {
		return Result{Directive: DirectiveNoFileComp}
	}
	list := []Candidate{{"--since", "how far back to read: days (7d) or a duration (36h, 90m)", GroupDevopsy}, {"--follow", "then each line as it is written, until interrupted", GroupDevopsy}}
	if !slices.ContainsFunc(given, func(w string) bool { return w == "--json" || w == "--borders" || w == "--no-borders" }) {
		list = append(list, jsonCandidate, bordersCandidate, noBordersCandidate)
	}
	return options(given, cur, list...)
}
