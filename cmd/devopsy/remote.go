package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/update"
)

// releaseFlags are the flags that release to a target or roll it back
// (runRemoteRelease), by name: --releases and --release-steps are none.
var releaseFlags = []string{"--release", "--release-sync", "--release-no-sync", "--rollback"}

// runRemote handles `devopsy @target ...`.
func runRemote(cwd string, args []string, verbose int) int {
	// Outside a project only aliases exist.
	projectDir, _ := cli.FindProjectDir(cwd)
	// The project's .env can name the server and instance (DEVOPSY_SERVER,
	// DEVOPSY_INSTANCE).
	var projectEnv func(string) (string, bool)
	env := cli.NewEnv(os.Environ())
	if projectDir != "" {
		if err := cli.LoadDotenv(env, filepath.Join(projectDir, ".env")); err != nil {
			return failErr(err)
		}
		projectEnv = env.Lookup
	}
	remote.Color = report.Default().Color()
	remote.ColorForced = os.Getenv("NO_COLOR") == "" && cli.ColorForced(os.LookupEnv)
	if verbose > 0 {
		// Each SSH session (-vv: and its script), with the project's secrets
		// masked. devopsy on the server is verbose too.
		secrets := cli.NewSecrets(env, localSecrets(projectDir))
		remote.Verbose = true
		remote.Trace = report.Default().WithMask(secrets.Mask)
	}
	// @[<server>:][<instance>/]<environment>, or an alias. Help needs no
	// server: it only explains.
	addr := strings.TrimPrefix(args[0], "@")
	help := len(args) == 1 || args[1] == "--help" || args[1] == "-h" || cli.HelpAsked(args[1:])
	// A lone flag devopsy does not know is a typo, whatever the address:
	// compose's flags never stand alone. Before any connection.
	if err := cli.LoneUnknownFlag(args[1:]); err != nil {
		return failErr(err)
	}
	// A placeholder copied unchanged is named as one, before what the address lacks for the
	// command.
	if err := remote.BraceError(addr); err != nil && !help {
		return failErr(&cli.ExitError{Code: cli.UsageCode, Err: err})
	}
	load := remote.LoadTarget
	serverOnly := false
	switch {
	case len(args) > 1 && (slices.Contains(cli.ServerScope, args[1]) || needsServer(projectDir, args[1])):
		// Only its server: @<server> works too.
		load, serverOnly = remote.ServerTarget, true
	case help:
		load = remote.DescribeTarget
	case len(args) > 1 && strings.HasSuffix(addr, ":"):
		return failErr(&cli.ExitError{Code: cli.UsageCode, Err: &report.Failure{Msg: args[1] + " needs an environment", Remedies: []report.Remedy{
			report.Fix("name one of the server's after the colon " + report.Example("@"+addr+"prod")), report.Hint("the server's environments, under projects:", "devopsy @"+addr+" --server-info")}}})
	}
	t, err := typedTarget(load, projectDir, args[0], projectEnv)
	var server []report.Remedy
	bareServer := false
	if err != nil && !help && len(args) > 1 {
		// Maybe a server named alone, for a command that needs an
		// environment: the error stays, a typo in a name being as likely.
		// Or a server with a port, its : left out (@vm1:5369). Outside a
		// project only an alias names an environment: no server's is offered.
		if st, serr := remote.ServerTarget(projectDir, addr, projectEnv); projectDir != "" && serr == nil && st.Name == "" {
			bareServer = true
			server = append(server, report.Fix("for a server, "+args[1]+" needs one of its environments after a colon "+report.Example("@"+st.Host+":prod")))
			// Its environments' list only for a name that reaches a server: a typo of an
			// environment's (@prd) would send it to a host that is none.
			if serverResolves(st.Host, remote.SSHEffective, net.DefaultResolver.LookupHost) {
				server = append(server, report.Hint("the server's environments, under projects:", "devopsy @"+st.Host+": --server-info"))
			}
		} else if st, serr := remote.ServerTarget(projectDir, addr+":", projectEnv); strings.Contains(addr, ":") && serr == nil && st.Name == "" && (projectDir != "" || serverOnly) {
			if serverOnly {
				server = append(server, report.Fix("for a server with a port:", "devopsy @"+st.Host+": "+args[1]))
			} else {
				server = append(server, report.Fix("for a server with a port, "+args[1]+" needs one of its environments after a colon "+report.Example("@"+st.Host+":prod")), report.Hint("the server's environments, under projects:", "devopsy @"+st.Host+": --server-info"))
			}
		}
	}
	if err != nil {
		// Help only explains: it never needs the target.
		if printFlagHelp(args[1:], true) {
			return 0
		}
		// A server named alone where an environment is needed (an address missing, as
		// @<server>: is): what failed decides, never whether the address reads as a server (a
		// project with no project: stays config). One none by its grammar is typedTarget's.
		if bareServer && (errors.As(err, new(*remote.NoEnvironmentError)) || errors.As(err, new(*remote.AddressError))) {
			// Both readings: the name is neither of the project's, and as a server it lacks
			// the environment the flag needs.
			err = &cli.ExitError{Code: cli.UsageCode, Err: &report.Failure{
				Msg: addr + " is no environment or alias of this project; as a server, " + args[1] + " needs an environment",
				Err: err}}
		}
		return failErr(err, server...)
	}
	// A target with an environment was checked as it loaded (LoadTarget);
	// a server alone is checked here, help never.
	if serverOnly && !help {
		if err := remote.PortError(t.Host); err != nil {
			return failErr(err)
		}
	}
	args = args[1:]
	if len(args) > 1 && (args[0] == "--help" || args[0] == "-h") {
		return usage(nil, cli.UsageError{Flag: args[0], Word: args[1], Usage: "@" + addr + " --help"})
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(styleFor(os.Stdout).help(cli.Usage(projectDir)))
		return 0
	}

	// `devopsy @t --release --help` explains instead of releasing.
	if printFlagHelp(args, true) {
		return 0
	}

	// environments and schema explain local config: on a server they would
	// describe the release's copy and the server's own user config.
	if args[0] == "--debug" && len(args) > 1 && (args[1] == "environments" || args[1] == "schema") {
		return usage(t, cli.UsageError{Flag: "--debug", Word: args[1], Details: []string{"--debug " + args[1] + " is about this machine's config"},
			Remedies: []report.Remedy{report.Fix("run it without a target:", "devopsy --debug "+strings.Join(args[1:], " "))}})
	}
	if args[0] == "--debug" {
		if u := debugArgs(args[1:]); u != nil {
			return usage(t, *u)
		}
	}
	if args[0] == "--env" {
		if u := cli.EnvWords(args[1:]); u != nil {
			return usage(t, *u)
		}
	}

	// A user-level target belongs to no project, so nothing may be released
	// to it from wherever devopsy happens to run: only from its source,
	// where it then acts as the project's own target.
	release := slices.Contains(releaseFlags, args[0])
	if release {
		ok, why := t.ReleasesHere(projectDir)
		if !ok {
			return fail(why)
		}
		t.User = false
	}

	// The compose project: <project>[-<instance>]-<environment>, whatever
	// compose.yaml's name: says, and whatever the local COMPOSE_PROJECT_NAME
	// is: nothing of the local environment goes to a server (one exported
	// for local work would put every environment under one project). A
	// user-level target without source belongs to no local project: the
	// server's own files name it (target.env in releases).
	projectName := ""
	if t.Project != nil && t.Name != "" {
		projectName = t.ComposeName()
	}

	tty := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	ssh := func(script string, stdin io.Reader, tty bool) int {
		code, err := remote.Call{Target: t, Script: script, Stdin: stdin, TTY: tty}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		return code
	}

	if release {
		return runRemoteRelease(cwd, t, projectName, projectDir, projectEnv, args)
	}

	switch args[0] {
	case "--shell-host":
		// What runs in a shell is the operator's typing, never the command that opened it: a
		// hint there to run it again would open another shell.
		remote.Command = ""
		root := len(args) == 2 && args[1] == "--root"
		if len(args) > 1 && !root {
			u := cli.UsageError{Flag: "--shell-host", Word: args[1]}
			if args[1] == "--root" {
				u.Flag, u.Word = "--shell-host --root", args[2]
			}
			// A command runs at an environment: a server named alone has none to offer it at, so
			// the fix names the words typed to replace, an environment of that server's the example.
			ref := targetRef(t)
			fix := report.Fix("for one command, type an environment's address " + report.Example("@"+ref+"prod") + " in place of @" + ref + " " + u.Flag)
			if t.Name != "" {
				fix = report.Offer(report.Fix, "for one command:", report.Cmd("devopsy @"+ref+" "+report.CommandPlaceholder.Word, report.CommandPlaceholder))
			}
			u.Remedies = []report.Remedy{fix}
			return usage(t, u)
		}
		if root {
			// -l comes before the destination, so it wins over its user@
			// and ~/.ssh/config's User.
			code, err := remote.Call{Target: t, Script: remote.RootUserShellScript(), TTY: tty, Options: []string{"-l", "root"}}.Run(context.Background())
			if err != nil {
				return failErr(err)
			}
			return code
		}
		if t.Name == "" {
			return ssh(remote.RootShellScript(t), nil, tty)
		}
		return ssh(remote.ShellScript(t), nil, tty)

	case "--environments":
		if len(args) > 1 {
			return usage(t, cli.UsageError{Flag: "--environments", Word: args[1]})
		}
		if t.Project == nil {
			return fail("--environments lists a project's environments: run it in its checkout, or through an alias")
		}
		return listEnvironments(t.Project, []string{t.Host})

	case "--upgrade":
		switch {
		case len(args) > 2:
			return usage(t, cli.UsageError{Flag: "--upgrade " + args[1], Word: args[2]})
		case len(args) == 2 && !update.IsTag(args[1]):
			return usage(t, cli.UsageError{Flag: "--upgrade", Word: args[1], Details: []string{"it takes a release tag, like v0.9.0"}})
		}
		return ssh(remote.UpgradeScript(args[1:]), nil, tty)

	case "--match-server-version":
		return runMatchServerVersion(t, args[1:])

	case "--ssh-config":
		return runSSHConfig(t, args[1:])

	case "--vars", "--vars-project", "--vars-instance":
		// A user-level target belongs to no project: its values never come
		// from the .env of whatever project devopsy runs in.
		values := env
		if t.User {
			values = cli.NewEnv(os.Environ())
		}
		return runVars(t, args[0], args[1:], values)

	case "--releases":
		return runReleases(t, projectName, args[1:])

	case "--destroy":
		return runDestroy(t, projectName, args[1:])

	case "--snapshot":
		return runSnapshot(t, projectName, args[1:])

	case "--snapshots":
		return runSnapshots(t, projectName, args[1:])

	case "--reload":
		return runReload(t, projectName, args[1:])

	case "--sync", "--reset":
		return runSync(t, projectName, args[0] == "--reset", args[1:])

	case "--inherit":
		return runInherit(t, projectName, args[1:])

	case cli.ExportFlag:
		return runRemoteExport(t, projectName, args[1:])

	case ForwardFlag:
		return runForward(t, projectName, args[1:])

	case cli.ImportFlag:
		return runRemoteImport(t, projectName, args[1:])

	case "--ssh-keys":
		return runSSHKeys(t, args[1:])

	case "--ssh-keys-generate":
		return runSSHKeysGenerate(t, args[1:])

	case "--project-users":
		return runProjectUsers(t, args[1:])

	case "--server-info":
		return runServerInfo(t, args[1:])

	case "--activity":
		return runActivity(t, args[1:])

	case "--server-setup":
		return runServerSetup(t, args[1:])

	case "--gc":
		return runGC(t, args[1:])

	case "--reboot":
		return runReboot(t, args[1:])

	case "--status":
		return runRemoteStatus(t, args[1:])

	case "--log":
		if len(args) > 2 || (len(args) == 2 && strings.HasPrefix(args[1], "-")) {
			return usage(t, cli.WordsError("--log", args[1:], "[<release id>]"))
		}
		prefix := ""
		if len(args) == 2 {
			prefix = args[1]
		}
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.LogReadScript(t, prefix), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		files, err := logParts(out.Bytes())
		if err != nil {
			// A refusal printed no log and said why.
			if code != 0 {
				return code
			}
			return failErr(err)
		}
		// Both logs are the server's to write, the session's too: shown as a session's lines are.
		printLog(t, joinLogs(files))
		return code

	default:
		// A local command that needs an address runs on the operator's
		// machine, given it as typed; one that takes none fails on the
		// operator's machine, before connecting: the server's devopsy
		// would refuse it too, once connected.
		if dir := commandsDir(t, projectDir); dir != "" && slices.Contains(cli.CustomCommands(dir), args[0]) {
			run, err := cli.CheckCommand(dir, args[0], cli.Addressed)
			if err != nil {
				return failErr(err)
			}
			if run.RunsLocal() {
				return runAddressed(filepath.Dir(dir), addr, args, verbose)
			}
		}
		return ssh(remote.RunScript(t, projectName, args), nil, tty)
	}
}

// typedTarget loads an address as it was typed, its @ optional, by load (remote.LoadTarget,
// ServerTarget, DescribeTarget): one that is none by its grammar (remote.AddressError, an empty
// one among them) is the command line's mistake, a usage error.
func typedTarget(load func(string, string, func(string) (string, bool)) (*remote.Target, error), projectDir, typed string, projectEnv func(string) (string, bool)) (*remote.Target, error) {
	t, err := load(projectDir, strings.TrimPrefix(typed, "@"), projectEnv)
	if errors.As(err, new(*remote.AddressError)) {
		err = &cli.ExitError{Code: cli.UsageCode, Err: err}
	}
	return t, err
}

// runRemoteRelease is @<target> --release, --release-sync, --release-no-sync
// and --rollback.
func runRemoteRelease(cwd string, t *remote.Target, projectName, projectDir string, projectEnv func(string) (string, bool), args []string) int {
	// --release-sync and --release-no-sync are releases that sync
	// whatever the child's state, or never; what is recorded, run and
	// said is a release.
	rollback := args[0] == "--rollback"
	syncFlag, noSync := args[0] == "--release-sync", args[0] == "--release-no-sync"
	kind := "release"
	if rollback {
		kind = "rollback"
	}
	w, done := readSyncWords(t, args[0], args[1:], func(a, next string) cli.UsageError {
		return cli.UsageError{Flag: args[0], Word: a, Details: []string{fmt.Sprintf("what it runs is the environment's %s: steps in %s", kind, t.File)}}
	})
	if done >= 0 {
		return done
	}
	yes, accept := w.yes, w.accept
	if syncFlag && t.Parent == "" {
		return fail(fmt.Sprintf("%s: @%s is not a child: environment %s has no parent: in %s", args[0], targetRef(t), t.Name, cmp.Or(t.File, "the project's config")))
	}
	steps := t.Release
	if rollback {
		// What the server runs is the restored release's rollback:,
		// read there (RollbackScript); the checkout's gives only its
		// local before and after steps, which run here.
		steps = t.Rollback
		if steps == nil {
			steps = &remote.Steps{}
		}
	} else if steps == nil || len(remote.StepArgs(steps.Run)) == 0 {
		return fail(missingSteps(t, kind))
	}
	// A release carries its reload: and destroy: steps too, which run
	// on the server: a command that only runs on the operator's
	// machine fails them only once they run, past a reload's checks.
	scoped := []stepSet{{key: kind, steps: steps, remote: !rollback}}
	if !rollback {
		scoped = append(scoped, stepSet{key: "reload", steps: &remote.Steps{Run: t.Reload}, remote: true}, stepSet{key: "destroy", steps: &remote.Steps{Run: t.Destroy}, remote: true})
	}
	if err := checkStepScopes(t, projectDir, scoped...); err != nil {
		return failErr(err)
	}

	// The whole run is recorded and saved on the server once it has
	// been touched: devopsy @<target> --log.
	what := kind
	rlog := newReleaseLog(what, t)
	log := report.Default().Tee(rlog.Line)
	stop := func(err error) int {
		log.Fail(err)
		return 1
	}
	session := func(script string) int {
		return liveSession(t, script, rlog, log, releaseWords(t, kind))
	}
	// save ends the log with code and saves it in release id's
	// directory on the server: a rollback's is appended to the log of
	// the release it restores, which its script names.
	save := func(id string, code int) int {
		if id == "" {
			rlog.save(t, what, code, "", rollingBackTo, true)
		} else {
			rlog.save(t, what, code, id, nil, false)
		}
		return code
	}
	local := func(phase string, list []string, commit string) int {
		for _, step := range list {
			timer := log.Start(fmt.Sprintf("running the local step 'devopsy %s' (%s)", step, phase))
			if code := runLocalStep(t, projectDir, remote.StepArgs(step), commit); code != 0 {
				rlog.Line(report.Line(report.InfoLevel, fmt.Sprintf("'devopsy %s' exited %d", step, code)))
				return code
			}
			timer.Stop(fmt.Sprintf("'devopsy %s' done", step))
		}
		return 0
	}

	if rollback {
		if code := local("before", remote.Commands(steps.Before, false), ""); code != 0 {
			return fail(fmt.Sprintf("a before step failed (%d): nothing changed on @%s", code, targetRef(t)))
		}
		total := log.Start(fmt.Sprintf("rolling back @%s (%s:%s)", targetRef(t), t.Host, t.Path))
		if code := session(imagesAccept(accept) + remote.RollbackScript(t, projectName)); code != 0 {
			return save("", code)
		}
		if code := local("after", remote.Commands(steps.After, false), ""); code != 0 {
			log.Error(fmt.Sprintf("an after step failed (%d): the rollback stays", code))
			return save("", 1)
		}
		total.Stop("rolled back @" + targetRef(t))
		return save("", 0)
	}

	// The release's remote steps, the checkout's, sent in its script.
	phases := remote.RemotePhases(steps)

	// What the release uploads and where it comes from, read before any
	// session: build mode's list is git's, so outside a repository it
	// fails here, not after the checks on the server, and git failing in
	// a repository refuses whatever the mode.
	projectRoot := filepath.Dir(projectDir)
	repo := gitrepo.At(projectRoot, os.Environ())
	files, co, err := readProject(repo, t.Mode)
	if err != nil {
		return failErr(fmt.Errorf("%w: nothing changed", err))
	}
	record := co.record

	// Variables named like secrets that secrets: does not list: the
	// compose files' and the environment's env:, asked about before
	// anything runs.
	names, err := cli.ComposeVariables(projectDir)
	if err != nil {
		return failErr(err)
	}
	// What the project needs of the server's devopsy that no script's text shows: a server
	// that gives the uids its compose files read, and one that reads its config's instances.
	projectNeeds, err := cli.ProjectNeeds(projectDir, names)
	if err != nil {
		return failErr(err)
	}
	// Compose files that read the commit get one: before any session and before the local
	// before steps, one of which may push an image under the fallback tag.
	if commit, _ := releaseCommit(t, record.Commit); commit == "" && slices.Contains(names, remote.TargetCommitLine) {
		return failErr(commitless(t, repo))
	}
	for k := range t.Env {
		names = append(names, k)
	}
	if err := confirmUnnamedSecrets(names, t.Project, yes); err != nil {
		return failErr(err)
	}

	// What the release's activation needs is checked in the first
	// session to the server too, so a server lacking it refuses before
	// a new instance is asked about or a child's inherited variables
	// are written (review); a release opening none before its upload
	// is checked there, its local before steps run first (accepted:
	// no session of its own for it).
	// The activation's own: a sync's are checked where it is decided
	// (the child's current), and a release that does not sync runs on a
	// server lacking them.
	early := append(remote.NeedsOf(remote.ActivateScript(t, "0", projectName, phases, nil)), projectNeeds...)

	// A role taken by another compose project on the server fails before
	// anything is uploaded (--prepare-release checks it again, under the
	// release lock).
	if role, _, err := cli.ProjectRoles(projectDir); err != nil {
		return failErr(err)
	} else if role != "" {
		var out bytes.Buffer
		if code, err := (remote.Call{Target: t, Script: remote.RoleHoldersScript(t, role), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: early}).Run(context.Background()); err != nil {
			return failErr(err)
		} else if code != 0 {
			return code
		}
		for _, holder := range strings.Fields(out.String()) {
			if holder != projectName {
				return fail(fmt.Sprintf("role %s is held by %s on %s: one compose project per role (%s=%s), nothing changed", role, holder, t.Host, cli.RoleLabel, role))
			}
		}
	}

	// A new instance is a new site: confirm it, unless --yes.
	if t.Instance != "" && !yes {
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.InstanceExistsScript(t), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: early}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		if strings.TrimSpace(out.String()) != "yes" {
			q := fmt.Sprintf("a new instance: %s has no %q instance of %s yet", t.Host, t.Instance, t.Project.Name)
			creates := fmt.Sprintf("this release creates it: %s, compose project %s, its own data and URL", t.Path, t.ComposeName())
			if !atTerminal() {
				return failErr(&report.Failure{Msg: q + ", and there is no terminal to confirm it on", Details: []string{creates}, Remedies: []report.Remedy{report.Fix("add --yes:", "devopsy @"+remote.HintAddress(t)+" --release --yes")}})
			}
			report.Info(q, creates)
			if !report.Default().Confirm(stdinReader, "create it?") {
				return fail("nothing released")
			}
		}
	}

	// A child's first release syncs its parent's data once current,
	// before its run step, so deploy runs on that data and no empty
	// site is ever served; --sync does it on any release. Decided and
	// checked before anything changes, so a release never goes live on
	// empty data after a late failure.
	var job *syncJob
	if t.Parent != "" {
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.CurrentExistsScript(t, nil), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: early}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		cur := remote.ParseCurrent(out.String())
		current := cur.Current
		first := !current
		syncs := !noSync && (syncFlag || first)
		if cur.Importing {
			return failErr(&report.Failure{Msg: "an import into @" + targetRef(t) + " is running: release once it is done: nothing changed", Remedies: []report.Remedy{remote.SeeHint(targetRef(t), "it", "--status")}})
		}
		// A partial copy from a sync is never run on: only a sync
		// completes it (the activation checks again); a sync is one
		// of the ways out of an import's too.
		if cur.Wiping && (!syncs || cur.Mark != nil) {
			return failErr(&report.Failure{Msg: remote.WipingSays(targetRef(t)) + ": nothing changed", Remedies: []report.Remedy{remote.ResetFix(remote.HintAddress(t))}})
		}
		if cur.Mark != nil && !syncs {
			fixes := []report.Remedy{report.Fix("release and sync:", "devopsy @"+remote.HintAddress(t)+" --release-sync"), report.Fix("sync alone:", "devopsy @"+remote.HintAddress(t)+" --sync"), remote.ResetFix(remote.HintAddress(t))}
			msg := remote.MarkSays(cur.Mark.Code, cur.Mark.From, "@"+targetRef(t), "@"+targetRef(t)+"'s data", "nothing changed", "")
			if cur.Mark.IsImport() {
				fixes = remote.ImportFixes(remote.HintAddress(t), cur.Mark.From, true)
			} else if cur.Mark.IsRestore() {
				fixes = remote.RestoreFixes(remote.HintAddress(t), cur.Mark.From, t.Parent != "")
			} else if !current {
				fixes = []report.Remedy{report.Fix("release it: a first release syncs", "devopsy @"+remote.HintAddress(t)+" --release")}
			}
			return failErr(&report.Failure{Msg: msg, Remedies: fixes})
		}
		// A sync reads the data labels, which an older devopsy takes
		// for none: refused here, before the upload; a release that
		// does not sync goes on.
		if syncs && !cur.DataLabels {
			msg := "the server's devopsy lacks what this needs (" + remote.DataCopyFeature + "): upgrade it (" + remote.UpgradeHint(t) + ")"
			if os.Getenv(remote.FeatureCheckEnv) != "warn" {
				return failErr(&report.Failure{Msg: msg + ", or set " + remote.FeatureCheckEnv + "=warn to go on at your own risk: nothing changed"})
			}
			report.Warn(msg + ": going on anyway (" + remote.FeatureCheckEnv + "=warn), and it may fail halfway")
		}
		if !noSync {
			if syncFlag || first {
				p := t.ParentTarget
				if t.ParentErr != nil {
					return failParent(t)
				}
				if job, err = syncPreflight(t, p, projectName, activity.KindRelease, &cur); err != nil {
					return failErr(fmt.Errorf("%w: nothing changed", err), report.Fix("release without the parent's data:", "devopsy @"+remote.HintAddress(t)+" --release-no-sync"))
				}
				job.first = first
				// What this release takes from its parent, by the config it carries.
				if job.takes, err = remote.Inherits(projectDir, t.Name); err != nil {
					return failErr(err)
				}
				job.takesKnown = true
			}
			// Replacing a live child's data asks, as --sync does; a first
			// release has none to lose.
			if syncFlag && !first && !yes {
				if err := confirmSync(t, job.parent, "the release's run step runs on it", "nothing released"); err != nil {
					return failErr(err)
				}
			}
		}
	}

	record.Stamp(time.Now())
	commit, _ := releaseCommit(t, record.Commit)
	before := remote.Commands(steps.Before, false)
	if code := local("before", before, commit); code != 0 {
		return fail(fmt.Sprintf("a before step failed (%d): nothing changed on @%s", code, targetRef(t)))
	}
	// The local before steps may have changed the checkout (a file made, a version bump
	// committed): read again, after them and before the first write on a server. The record
	// keeps the commit and branch the steps were given, in image mode its images' commit.
	if len(before) > 0 {
		var again gitReading
		if files, again, err = readProject(repo, t.Mode); err != nil {
			return failErr(fmt.Errorf("%w: nothing changed on @%s", err, targetRef(t)))
		}
		moved := again.record.Commit != record.Commit
		if moved {
			msg, recorded := movedWords(record.Commit, again.record.Commit)
			log.Say(report.WarnLevel, msg, []string{recorded, movedDetail(t.Mode, releaseCommitWords(t, record.Commit))})
		}
		record.Dirty = record.Commit != "" && (again.record.Dirty || moved)
		// As the first reading: changes outside .devopsy/ are said only beside a recorded commit,
		// the one the release's images come from.
		co.dirtyOutside = record.Dirty && again.dirtyOutside
	}
	// What a sync inherits, after the local before steps and before
	// the upload: a first release's into shared/inherit.env, so the
	// variables check finds it; a later one's into the pending file
	// the sync reads, moved into place once the copy is in.
	if job != nil {
		cut := cutWords{nothing: "nothing released", left: "nothing released"}
		if err := inheritVars(context.Background(), job, rlog, !job.first, cut); err != nil {
			return failInherit(err, cut)
		}
	}
	src := record.Mode
	if record.Commit != "" {
		src += ", " + record.CommitWords()
		if record.Dirty {
			src += " with uncommitted changes"
		}
	}
	size, err := remote.Size(projectRoot, files)
	if err != nil {
		return stop(err)
	}
	total := log.Start(fmt.Sprintf("releasing to @%s (%s:%s): %d files, %s, %s",
		targetRef(t), t.Host, t.Path, len(files), report.Bytes(size), src))
	for _, k := range t.KeepsOff() {
		if k.Kind == "release" {
			log.Say(report.WarnLevel, fmt.Sprintf("%s's snapshots: release: sets keep %s, and release snapshots are off there", t.Name, keepWord(k.Keep)),
				[]string{fmt.Sprintf("to turn them on, in %s: snapshots: {release: {enabled: true, keep: %s}}", cmp.Or(t.From["snapshots.release.keep"], "its config"), keepWord(k.Keep))})
		}
	}
	if co.dirtyOutside {
		log.Warn(fmt.Sprintf("uncommitted changes outside .devopsy/ are not released in image mode: images come from the registry (DEVOPSY_RELEASE_COMMIT=%s)",
			releaseCommitWords(t, record.Commit)))
	}

	// The upload's progress, on a terminal only; the log gets its
	// summary.
	var progressOut io.Writer
	if term.IsTerminal(int(os.Stderr.Fd())) {
		progressOut = os.Stderr
	}
	gate := new(atomic.Bool)
	progress := newUploadProgress(progressOut, size, gate)
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(remote.Pack(pw, projectRoot, files, map[string][]byte{
			remote.RecordFile:    record.JSON(),
			remote.TargetEnvFile: targetEnv(t, projectName, record.Commit),
		}, progress.add))
	}()
	// What the server says (a refusal, an error) starts on a line of
	// its own, and no redraw follows it.
	shown := remote.Show(t)
	errOut := shown.Err
	// Interrupted, the session ends: what the upload left (its .tmp)
	// goes with the next release.
	upCtx, upStop := interruptibleSession()
	// Gated: the project goes once the server holds the release lock.
	// The server names the release (remote.UploadScript), on stdout.
	var idOut bytes.Buffer
	// What its activation needs is checked here too, before anything
	// is uploaded (its id is the server's: any one gives the same
	// needs).
	var syncOpts *remote.SyncOptions
	if job != nil {
		syncOpts = &remote.SyncOptions{}
	}
	upNeeds := append(remote.NeedsOf(remote.ActivateScript(t, "0", projectName, phases, syncOpts)), projectNeeds...)
	// Its stderr alone is logged: its stdout is the server's answer, a result.
	code, err := remote.Call{Target: t, Script: remote.UploadScript(t, activity.KindRelease, job != nil), Stdin: pr, Stdout: &idOut, Stderr: report.Sinks(progress.before(errOut), rlog),
		AlsoNeeds: upNeeds, Gate: true, GateOpened: gate, NoInterrupt: true}.Run(upCtx)
	id := strings.TrimSpace(idOut.String())
	pr.Close()
	upInterrupted := upCtx.Err() != nil
	upStop()
	shown.Flush()
	progress.clear()
	if upInterrupted {
		log.Error("interrupted during the upload: nothing changed on @" + targetRef(t))
		return 130
	}
	if err == nil && code == 0 && !remote.ReleaseIDFormat.MatchString(id) {
		err = fmt.Errorf("the server named no release (%q)", id)
	}
	if err == nil && code == 0 {
		log.Info(progress.done(id))
	}
	if err != nil || code != 0 {
		if err != nil {
			return stop(err)
		}
		if code == sshLost {
			log.Error(lostSays(t, "during the upload", "nothing changed there"))
		}
		return code
	}
	// A release that went live with services left down (said) runs its local after steps still,
	// then fails.
	code = 0
	if job == nil {
		code = session(imagesAccept(accept) + remote.ActivateScript(t, id, projectName, phases, nil))
	} else {
		log.Info(fmt.Sprintf("syncing @%s's data into it before its run step (--release-no-sync skips it)", targetRef(job.parent)))
		flag := "--release-sync"
		if job.first {
			flag = "--release"
		}
		script := imagesAccept(accept) + remote.ActivateScript(t, id, projectName, phases, job.sameServer(&remote.SyncOptions{From: job.parent.Address, ID: job.id, Images: job.images, Again: flag}))
		code = runSyncSession(job, script, true, rlog)
	}
	if code != 0 && code != remote.LiveServicesDownExit {
		return save(id, code)
	}
	if code := local("after", remote.Commands(steps.After, false), commit); code != 0 {
		log.Error(fmt.Sprintf("an after step failed (%d): the release stays", code))
		return save(id, 1)
	}
	if code == remote.LiveServicesDownExit {
		return save(id, 1)
	}
	total.Stop("released " + id)
	return save(id, 0)
}

// failParent reports a child whose parent could not be resolved
// (ParentErr, which says how to name its server), with the way around
// it: a release without the parent's data for now.
func failParent(t *remote.Target) int {
	return failErr(t.ParentErr,
		report.Fix("release without "+t.Parent+"'s data for now, and sync it once its server is named:", "devopsy @"+remote.HintAddress(t)+" --release-no-sync"))
}

// needsServer reports whether name is a local project command that needs
// only a server: its address resolves as a server's.
func needsServer(projectDir, name string) bool {
	if projectDir == "" || !slices.Contains(cli.CustomCommands(projectDir), name) {
		return false
	}
	run, err := cli.ReadCommandRun(filepath.Join(projectDir, "commands", name))
	return err == nil && run.Needs == "server"
}

// runAddressed runs a local command that needs an address: devopsy again,
// replacing this one, in the command's project, with the address as typed.
func runAddressed(root, address string, args []string, verbose int) int {
	self, err := os.Executable()
	if err != nil {
		return failErr(err)
	}
	if err := os.Chdir(root); err != nil {
		return failErr(err)
	}
	argv := []string{self}
	for range verbose {
		argv = append(argv, "-v")
	}
	argv = append(argv, args...)
	err = syscall.Exec(self, argv, cli.CommandTargetEnviron(os.Environ(), address))
	report.Fail(err)
	return 126
}

// commandsDir is the .devopsy/ whose commands t runs, as far as this
// machine knows: the project's, an alias's source's, else "".
func commandsDir(t *remote.Target, projectDir string) string {
	if !t.User {
		return projectDir
	}
	if src := t.SourceDir(); src != "" {
		return filepath.Join(src, ".devopsy")
	}
	return ""
}

// stepScopeErr is err, cli.CheckCommand's refusal of the command a step
// names, as step's refusal: its message alone, since the fix it carries is
// the command to type instead (devopsy @<target> <name>), and a step is
// fixed in the config that names it.
func stepScopeErr(step string, err error) error {
	return errors.New(step + ": " + err.Error())
}

// stepSet is steps of t's config under its key (release, rollback, reload, destroy), and
// whether its remote ones run from the checkout (a rollback's run on the server from the
// restored release's).
type stepSet struct {
	key    string
	steps  *remote.Steps
	remote bool
}

// checkStepScopes refuses, before anything changes, steps naming a project command where
// its ## Run: and ## Needs: say it does not run (local steps run on the operator's machine,
// the others on the server), and a step of the checkout's release whose word is neither a
// project command nor a compose command, which the server would find only past the switch
// (cli.StepWordError), naming where the step is.
func checkStepScopes(t *remote.Target, projectDir string, sets ...stepSet) error {
	cmds := cli.CustomCommands(projectDir)
	refused := func(set stepSet, what, why string) error {
		where := t.Name + "'s " + set.key + ":"
		if from := t.From[set.key]; from != "" {
			where += ", from " + from
		}
		return &report.Failure{Msg: what + " " + why, Details: []string{where}}
	}
	// words: whether the step's word is checked, a remote before step's running in the
	// current release, with its commands.
	check := func(set stepSet, what, step string, onTarget, words bool) error {
		args := stepCommand(remote.StepArgs(step))
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return nil
		}
		if !slices.Contains(cmds, args[0]) {
			if why := cli.StepWordError(projectDir, args[0], os.Environ()); why != "" && words {
				return refused(set, what, why)
			}
			return nil
		}
		// A local step has its target: a command that needs one gets it.
		where := cli.OnServer
		if !onTarget {
			where = cli.Bare
			if run, err := cli.ReadCommandRun(filepath.Join(projectDir, "commands", args[0])); err == nil && run.Needs != "" {
				where = cli.Addressed
			}
		}
		if _, err := cli.CheckCommand(projectDir, args[0], where); err != nil {
			step := "a remote step"
			if !onTarget {
				step = "a local step"
			}
			return stepScopeErr(step, err)
		}
		return nil
	}
	for _, set := range sets {
		s := set.steps
		if s == nil {
			continue
		}
		var all []error
		for i, st := range append(append([]remote.Step{}, s.Before...), s.After...) {
			what := "a remote step"
			if !st.Remote {
				what = "a local step"
			}
			before := i < len(s.Before)
			all = append(all, check(set, what, st.Cmd, st.Remote, !st.Remote || set.remote && !before))
		}
		for _, c := range s.Prepare {
			all = append(all, check(set, "a prepare step", c, true, set.remote))
		}
		run := "the run step"
		if set.key == "reload" || set.key == "destroy" {
			run = "the " + set.key + " step"
		}
		all = append(all, check(set, run, s.Run, true, set.remote))
		if err := errors.Join(all...); err != nil {
			return err
		}
	}
	return nil
}

// gitReading is what git says of a release's project for its record: the record, with no time yet,
// and, in image mode, whether changes outside .devopsy/ go unreleased.
type gitReading struct {
	record       remote.Record
	dirtyOutside bool
}

// readProject reads repo's project for a release in mode: the files it uploads (remote.Files)
// and what git says of it; git failing in a repository is an error.
func readProject(repo gitrepo.Repo, mode string) ([]string, gitReading, error) {
	var co gitReading
	files, err := remote.Files(repo, mode)
	if err != nil {
		return nil, co, err
	}
	if co.record, err = remote.NewRecord(repo, mode, os.Getenv); err != nil {
		return nil, co, err
	}
	if mode == remote.ModeImage && co.record.Dirty {
		if co.dirtyOutside, err = remote.DirtyOutsideDevopsy(repo); err != nil {
			return nil, co, err
		}
	}
	return files, co, nil
}

// releaseCommit is the DEVOPSY_RELEASE_COMMIT a release of t gives its local steps, its
// devopsy-target.env and so its images: the pin in t's env (remote.TargetCommitLine, set and
// not empty), else recorded, its record's commit; pinned says which.
func releaseCommit(t *remote.Target, recorded string) (commit string, pinned bool) {
	if v := t.Env[remote.TargetCommitLine]; v != "" {
		return v, true
	}
	return recorded, false
}

// releaseCommitWords is a release of t's DEVOPSY_RELEASE_COMMIT (releaseCommit) as its warnings
// name it: a pin whole, being any value the env sets (a version, a tag), and a recorded commit by
// its 10 characters (gitrepo.Short).
func releaseCommitWords(t *remote.Target, recorded string) string {
	if commit, pinned := releaseCommit(t, recorded); pinned {
		return commit
	}
	return gitrepo.Short(recorded)
}

// commitless is the refusal of a release of t, from repo's project, whose compose files read
// DEVOPSY_RELEASE_COMMIT with no commit to give them: its images would take the files'
// fallback, the same every release. Its fixes follow where the project stands in git
// (remote.RepositoryOf), setting the commit in the env last.
func commitless(t *remote.Target, repo gitrepo.Repo) error {
	root := repo.Dir()
	top, outer, err := remote.RepositoryOf(repo)
	if err != nil {
		return fmt.Errorf("%w: nothing changed", err)
	}
	var why string
	var fixes []report.Remedy
	switch {
	case top == "":
		why = root + " is in no git repository"
		fixes = []report.Remedy{remote.GitInitFix("make the project a repository, then commit its files:", root)}
	case outer:
		// Ignored by the outer repository, or never added, only staged, or in one with no commit
		// yet: its fixes differ, asked only here.
		ignored, err := repo.Has("check-ignore", "-q", "--", ".")
		if err != nil {
			return fmt.Errorf("%w: nothing changed", err)
		}
		why = root + " is in the repository " + top + " and not committed there"
		fixes = remote.OuterFixes(root, top, ignored, true)
	default:
		why = "the repository " + root + " has no commit yet"
		fixes = []report.Remedy{report.Fix("commit the project's files")}
	}
	// The environment's key as the config writes it: a pattern's for an environment it matched.
	fixes = append(fixes, report.Fix("to name the commit yourself, set "+remote.TargetCommitLine+" in "+cmp.Or(t.Pattern, t.Name)+"'s env, in "+cmp.Or(t.File, "the project's config")))
	return &report.Failure{Msg: "the compose files read " + remote.TargetCommitLine + ", and this release has no commit: nothing changed",
		Details: []string{why, "without a commit, the project's images get the same tag every release"}, Remedies: fixes}
}

// movedWords is the warning of local before steps that changed the project's commit from first,
// what the release is recorded under, to now, either "" for none: its message, and its detail
// on the commit recorded.
func movedWords(first, now string) (msg, recorded string) {
	name := func(c string) string { return cmp.Or(gitrepo.Short(c), "none") }
	recorded = "the release is recorded under " + gitrepo.Short(first)
	if first == "" {
		recorded = "the release is recorded with no commit"
	}
	return fmt.Sprintf("the local before steps changed the project's commit: it was %s, now %s", name(first), name(now)), recorded
}

// movedDetail is what a release in mode uploads once its local before steps moved the commit:
// the checkout as they left it, in image mode beside the images of commit, the release's
// DEVOPSY_RELEASE_COMMIT as releaseCommitWords names it ("" for none).
func movedDetail(mode, commit string) string {
	if mode != remote.ModeImage {
		return "build mode uploads the checkout as the steps left it"
	}
	if commit == "" {
		return "image mode uploads .devopsy/ as the steps left it"
	}
	return "image mode uploads .devopsy/ as the steps left it, with the images of DEVOPSY_RELEASE_COMMIT=" + commit
}

// stepCommand is a step's arguments from its command word on: past devopsy's global words, as
// the server's devopsy reads them first (cli.GlobalWord).
func stepCommand(args []string) []string {
	for n := cli.GlobalWord(args); n > 0; n = cli.GlobalWord(args) {
		args = args[n:]
	}
	return args
}

// runLocalStep runs `devopsy args...` in the local project, for a
// release or rollback of t: with the target's env, a child's parent and,
// for a release, DEVOPSY_RELEASE_COMMIT, over the caller's environment.
// Never the server's shared/.env: its secrets stay there. Never
// DEVOPSY_TARGET, DEVOPSY_ENVIRONMENT or DEVOPSY_INSTANCE either: set,
// they mean a release on a server (devopsy-target.env), which projects'
// env capabilities test, and DEVOPSY_INSTANCE would reach the step's own
// devopsy calls. A command that needs the address declares it (## Needs:)
// and gets it in DEVOPSY_COMMAND_TARGET.
func runLocalStep(t *remote.Target, projectDir string, args []string, commit string) int {
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	cmd := exec.Command(self, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	for k, v := range t.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for _, kv := range parentEnv(t) {
		if _, ok := t.Env[kv[0]]; !ok {
			cmd.Env = append(cmd.Env, kv[0]+"="+kv[1])
		}
	}
	if commit != "" {
		cmd.Env = append(cmd.Env, "DEVOPSY_RELEASE_COMMIT="+commit)
	}
	// A command that needs an address gets the target's.
	if c := stepCommand(args); len(c) > 0 && slices.Contains(cli.CustomCommands(projectDir), c[0]) {
		if run, err := cli.ReadCommandRun(filepath.Join(projectDir, "commands", c[0])); err == nil && run.Needs != "" {
			cmd.Env = cli.CommandTargetEnviron(cmd.Env, t.Address)
		}
	}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return failErr(err)
	}
	return 0
}

// missingSteps explains how to define an environment's release or rollback steps,
// with a starting point for either mode: no --build or --pull, since the fetch
// builds and pulls before the switch, one after it is one more late failure, and
// a project user's door refuses a --pull but never.
func missingSteps(t *remote.Target, which string) string {
	remoteCmd := "up -d --wait --remove-orphans"
	return fmt.Sprintf(`environment %s has no %s steps: define them in %s, for example:

  environments:
    %s:
      %s: %s

That is the run step alone: one devopsy command on the server, once the
release is current; usually a project command (deploy). before, prepare
and after steps can go around it. See 'devopsy @%s --%s --help'.`,
		t.Name, which, t.File, cmp.Or(t.Pattern, t.Name), which, remoteCmd, t.Name, which)
}

// targetEnv renders a target's env as the release's devopsy-target.env
// (remote.TargetEnvFile, beside its code/), each line from the config under a comment naming
// where the config sets it (cli.OriginLine), which the loader reads back. commit is the
// release's git commit, if any. The lines it writes itself are remote.TargetOwnLine's, by
// which the variables check tells them from the config's.
func targetEnv(t *remote.Target, projectName, commit string) []byte {
	var b strings.Builder
	// The config, never one file of it: a line comes from defaults:, an instance's entry or the
	// environment, in config.yaml or the local file, as the comment over it says.
	fmt.Fprintf(&b, "# Written by devopsy from the project's config, for the %q environment.\n", t.Name)
	fmt.Fprintf(&b, "# Do not edit: change the config and release again, or override in shared/.env.\n")
	// The project's name, when devopsy derives it: so it is the same however
	// devopsy runs on the server, not "current".
	if projectName != "" && t.Env["COMPOSE_PROJECT_NAME"] == "" {
		b.WriteString(cli.DotenvLine("COMPOSE_PROJECT_NAME", projectName) + "\n")
	}
	// Where the environment sits: project, instance and target.
	if t.Project != nil {
		for _, kv := range [][2]string{{"DEVOPSY_PROJECT", t.Project.Name}, {"DEVOPSY_INSTANCE", t.Instance}, {"DEVOPSY_ENVIRONMENT", t.Name}, {"DEVOPSY_TARGET", t.Address}} {
			if _, ok := t.Env[kv[0]]; !ok {
				b.WriteString(cli.DotenvLine(kv[0], kv[1]) + "\n")
			}
		}
	}
	// Its parent, for a child: what syncs copy from.
	for _, kv := range parentEnv(t) {
		if _, ok := t.Env[kv[0]]; !ok {
			b.WriteString(cli.DotenvLine(kv[0], kv[1]) + "\n")
		}
	}
	// The commit released, for image tags: in image mode, compose.yaml can
	// use the image CI built from that commit, so each release, and each
	// rollback, runs its own image. One key, one line: a pin is the env's,
	// written below with its origin, and an env's empty value is no pin,
	// left out so the line read last on the server is the commit.
	commit, pinned := releaseCommit(t, commit)
	if commit != "" && !pinned {
		b.WriteString(cli.DotenvLine(remote.TargetCommitLine, commit) + "\n")
	}
	keys := make([]string, 0, len(t.Env))
	for k := range t.Env {
		if k == remote.TargetCommitLine && !pinned {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// The file by its base name: the operator's paths stay off the server.
		if key, file := t.EnvOrigin(k); key != "" {
			b.WriteString(cli.OriginLine(remote.OriginWords(key, filepath.Base(file))) + "\n")
		}
		b.WriteString(cli.DotenvLine(k, t.Env[k]) + "\n")
	}
	return []byte(b.String())
}

// parentEnv is DEVOPSY_PARENT and DEVOPSY_PARENT_TARGET for a child: its
// parent's name and resolved address.
func parentEnv(t *remote.Target) [][2]string {
	if t.Parent == "" {
		return nil
	}
	env := [][2]string{{"DEVOPSY_PARENT", t.Parent}}
	if t.ParentTarget != nil {
		env = append(env, [2]string{"DEVOPSY_PARENT_TARGET", t.ParentTarget.Address})
	}
	return env
}

// runDestroy implements `devopsy @target --destroy [--yes] [--purge]`: the
// environment's destroy step, then its directory on the server. It asks for
// the target's name unless --yes. Then the project's and instance's .env
// with their directories, when no environment is left in them: removed
// with --purge, asked at a terminal, else a warning saying how.
func runDestroy(t *remote.Target, projectName string, args []string) int {
	yes, purge := false, false
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--purge":
			purge = true
		default:
			return usage(t, cli.UsageError{Flag: "--destroy", Word: a})
		}
	}
	where := t.Host + ":" + t.Path
	terminal := term.IsTerminal(int(os.Stdin.Fd()))
	if !yes {
		// Its snapshots go too: how many, said. The count's session runs under the
		// destroy's needs, so an older server refuses before the name is typed, and a
		// count that fails stops it, as --gc's listing does, saying its own words.
		snaps := ""
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.SnapshotsScript(t, projectName), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: remote.NeedsOf(remote.DestroyScript(t, projectName))}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		n := 0
		for _, line := range strings.Split(out.String(), "\n") {
			if len(strings.Split(line, "\t")) >= 6 {
				n++
			}
		}
		if n == 1 {
			snaps = ", and its snapshot"
		} else if n > 1 {
			snaps = fmt.Sprintf(", and its %d snapshots", n)
		}
		if err := typeToGoOn(fmt.Sprintf("this runs the destroy step of %s's current release, if it has one, takes its containers, volumes and images down and removes %s: its releases and shared/ (data, .env)%s", t.Name, where, snaps), nil,
			envWord(t), "nothing removed", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	if _, err := gatedSession(t, remote.DestroyScript(t, projectName), strings.NewReader(remote.AckInput), nil,
		cutWords{failed: "could not destroy @" + targetRef(t), nothing: "nothing removed", left: "the destroy may have stopped halfway there", remedies: []report.Remedy{report.Fix("", "devopsy @"+targetRef(t)+" --destroy")}}); err != nil {
		return failErr(err)
	}
	return purgeLeftovers(t, purge, terminal)
}

// purgeLeftovers deals with the project's and instance's .env and their
// directories once --destroy left no environment in them: removed with
// --purge or a yes at the terminal, else a warning saying how.
func purgeLeftovers(t *remote.Target, purge, terminal bool) int {
	var out bytes.Buffer
	if code, err := (remote.Call{Target: t, Script: remote.LeftoverScript(t, false), Stdin: bytes.NewReader(nil), Stdout: &out}).Run(context.Background()); err != nil || code != 0 {
		return 0 // the environment is gone: what is left only waits
	}
	// Each level left with what it holds: its .env, else only the record of the images its
	// removals left (LeftoverScript).
	var dirs, envs []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		dir, what, _ := strings.Cut(line, "\t")
		if dir == "" {
			continue
		}
		dirs = append(dirs, dir)
		if what == "env" {
			envs = append(envs, dir)
		}
	}
	if len(dirs) == 0 {
		return 0
	}
	purgeHint := report.Hint("to remove them:", "devopsy @"+targetRef(t)+" --destroy --yes --purge")
	if len(envs) == 0 && !purge {
		// Nothing of the user's: a later pruning retries the images, and --purge forgets them.
		report.Say(report.InfoLevel, t.Host+" keeps "+strings.Join(dirs, " and ")+" for the images their removals left, which a later pruning retries", nil, purgeHint)
		return 0
	}
	if !purge && terminal {
		purge = report.Default().Confirm(stdinReader, fmt.Sprintf("no environment is left in %s: remove it and its .env, shared by its environments, too?", strings.Join(dirs, " and ")))
	}
	if !purge {
		report.Say(report.WarnLevel, t.Host+" keeps "+strings.Join(dirs, " and "),
			[]string{"no environment is left there: its .env stays, with what --vars-project or --vars-instance set, for the next environment released there"}, purgeHint)
		return 0
	}
	code, err := remote.Call{Target: t, Script: remote.LeftoverScript(t, true), Stdin: bytes.NewReader(nil)}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	return code
}

// imagesAccept is the line that names the services --accept-image lets
// through the images' checks (remote.ImagesAcceptEnv).
func imagesAccept(services []string) string {
	if len(services) == 0 {
		return ""
	}
	return remote.ImagesAcceptEnv + "=" + remote.Quote(strings.Join(services, " ")) + "\n"
}

// acceptImage reads --accept-image's value: services, comma separated,
// added to those given before.
func acceptImage(services []string, value string) []string {
	for _, svc := range strings.Split(value, ",") {
		if svc = strings.TrimSpace(svc); svc != "" && !slices.Contains(services, svc) {
			services = append(services, svc)
		}
	}
	return services
}

// liveWords are what liveSession says of what it runs (what: a release, a rollback, a restore,
// a snapshot, a reload).
type liveWords struct {
	what string
	// goesOn is said once interrupted past the point of no return,
	// cancelling when interrupted before it, slow when the server takes
	// a while to cancel, hadGone when it had passed that point already; cancelled, when set,
	// once the cancel is done (a cancel whose server says its end itself has none).
	goesOn, cancelling, slow, hadGone, cancelled utterance
	// after and before are what a session that ended with no word of its own left, past its
	// point of no return or before it: lost (lostSays), or failed with no error of devopsy's
	// (failedSays). at, when set, is for one that answered its beat but never printed its
	// switch's marker (remote.Call.Switched): the answer may never have reached the script,
	// which then cancelled.
	after, before, at sessionEnd
	// outcome, when set, says how a failed session ended where no error of the server's reached
	// the operator, from what the server shows after it (a restore's mark), and whether it said
	// one; else the failure is said by after or before.
	outcome func(code int) bool
}

// sessionEnd is what a session that ended with no word of its own left: when it ended, what that
// left there, true however it ended, and what shows more.
type sessionEnd struct {
	when, left string
	remedies   []report.Remedy
}

// lost is what is said of a session lost (lostSays).
func (e sessionEnd) lost(t *remote.Target) utterance {
	return says(lostSays(t, e.when, e.left), e.remedies...)
}

// failed is the ending said of a session of what that failed (code) with no error of
// devopsy's said (failedSays).
func (e sessionEnd) failed(t *remote.Target, what string, code int) utterance {
	return utterance{msg: failedSays(t, what, code, e.when, e.left), details: []string{"the lines above may say why"}, remedies: e.remedies}
}

// sayEnded says how a session of what on t that ended code, with no word of its own, ended: lost
// (sshLost, by lost), or failed (by failed) where no error of devopsy's reached the operator
// (erred, or the operator's own interrupt, which its caller says) and outcome, when set, said
// nothing. A 130 not the operator's is the server's cancel (its watcher took the session for gone),
// said by lost's pieces: its answer may never have reached the script.
func sayEnded(log *report.Logger, t *remote.Target, what string, code int, lost, failed sessionEnd, erred bool, outcome func(int) bool) {
	if code == remote.InterruptedExit {
		failed = lost
	}
	switch {
	case code == 0:
	case code == sshLost:
		lost.lost(t).say(log, report.ErrorLevel)
	case erred:
	case outcome != nil && outcome(code):
	default:
		// A failure no error of devopsy's said (a command that failed under the script's set -e,
		// its own words the last): the command fails, so devopsy says so, with what it left.
		failed.failed(t, what, code).say(log, report.ErrorLevel)
	}
}

// failedSays is what is said of a session of what on t that exited code, a failure, with no
// error of devopsy's reaching the operator (a command that failed in its script under set -e,
// its own words the last): when places it (or empty), left is what that left there.
func failedSays(t *remote.Target, what string, code int, when, left string) string {
	s := fmt.Sprintf("the %s on @%s failed (%d)", what, targetRef(t), code)
	if when != "" {
		s += " " + when
	}
	return s + ", and the server's devopsy said no error: " + left
}

// utterance is one line to say: its message, details and remedies.
type utterance struct {
	msg      string
	details  []string
	remedies []report.Remedy
}

// says is an utterance of msg and its remedies alone.
func says(msg string, remedies ...report.Remedy) utterance {
	return utterance{msg: msg, remedies: remedies}
}

func (s utterance) say(log *report.Logger, lv report.Level) {
	log.Say(lv, s.msg, s.details, s.remedies...)
}

// goesOnSays is what every session says once interrupted past its point
// of no return (a release's switch, a take's stopped pass, an import's
// first write, a sync's copy): what goes on, where it is (past, or
// empty), and what shows how it ends; a second Ctrl-C ends the session,
// never what goes on.
func goesOnSays(t *remote.Target, what, past string, shows report.Remedy) utterance {
	s := "interrupted: the " + what + " on @" + targetRef(t) + " goes on by itself"
	if past != "" {
		s = "interrupted " + past + ": the " + what + " on @" + targetRef(t) + " goes on by itself"
	}
	return utterance{msg: s, details: []string{"Ctrl-C again ends the session, not the " + what}, remedies: []report.Remedy{shows}}
}

// leavesNow is the detail of a cancel that takes a while: a second
// Ctrl-C leaves without waiting for it.
const leavesNow = "Ctrl-C again leaves now"

// releaseWords are an activation's, named by its kind: a release, a
// rollback, a full restore (a release of the snapshot's copy).
func releaseWords(t *remote.Target, kind string) liveWords {
	logs := remote.SeeHint(targetRef(t), "how it ends", "--log")
	return liveWords{
		what:       kind,
		goesOn:     goesOnSays(t, kind, "past the switch", logs),
		cancelling: says("interrupted: cancelling the " + kind + " on @" + targetRef(t)),
		cancelled:  says("interrupted: the " + kind + " on @" + targetRef(t) + " is cancelled, and nothing live changed there"),
		slow:       utterance{msg: "the server is cancelling it, first waiting for the release lock if another release holds it", details: []string{leavesNow}},
		// Killed there, it never ends: --status names it (cut).
		after:   sessionEnd{"at or after the switch", "the " + kind + " was at or past its switch there", []report.Remedy{logs, remote.SeeHint(targetRef(t), "whether it was cut off", "--status")}},
		before:  sessionEnd{"before the switch", "nothing went live there", []report.Remedy{remote.SeeHint(targetRef(t), "its releases", "--releases")}},
		at:      sessionEnd{"at the switch", "the " + kind + " went on to its switch there or was cancelled", []report.Remedy{remote.SeeHint(targetRef(t), "whether it went live", "--releases"), logs}},
		hadGone: says("it had switched already, and went on", logs),
	}
}

// liveSession runs script on t's server as an activation runs, with
// keepalives (a quiet run step over a dead connection would wait for
// TCP), never on a terminal: its stdin is a pipe devopsy keeps open
// (remote.WatchEnv), which the server watches, and devopsy takes Ctrl-C
// itself (ssh ignores it), the same at a terminal and in CI. The first
// closes the pipe, which before the point of no return (the disarm's
// BeatMarker answered, else the script's SwitchMarker: a release's
// switch, a take's stopped pass) cancels it
// there, and devopsy waits for the session; past it nothing listens, it
// goes on, which devopsy says (as soon as it knows, for one under way).
// A second Ctrl-C ends the session.
func liveSession(t *remote.Target, script string, rlog *releaseLog, log *report.Logger, words liveWords) int {
	stop := func(err error) int {
		log.Fail(err)
		return 1
	}
	r, w, err := os.Pipe()
	if err != nil {
		return stop(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A line when the session goes silent, until the first interrupt or its end.
	silence := newSilence()
	defer silence.Stop()
	sigs, taken, stopSigs := interrupts(silence)
	defer stopSigs()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	defer heartbeat(w)()
	// Past the point of no return: the disarm's byte answered, or the
	// switch's marker seen; between the two the script goes on on its
	// own, its switch under way (review round 9: a session lost there
	// said nothing went live).
	var past, switched, erred atomic.Bool
	live := past.Load
	go func() {
		code, err := remote.Call{Target: t, Script: remote.WatchEnv + "=1\n" + script, Heartbeat: true, Stdin: r, Log: rlog,
			Beat: w, Live: &past, Switched: &switched, ErrorSeen: &erred, Steered: true, Interrupted: taken, Silence: silence}.Run(ctx)
		done <- result{code, err}
	}()
	var res result
	var slow <-chan time.Time
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	interrupted, said := false, false
	goesOn := func() {
		if !said {
			said, slow = true, nil
			words.goesOn.say(log, report.WarnLevel)
		}
	}
wait:
	for {
		select {
		case res = <-done:
			break wait
		case <-tick.C:
			if interrupted && live() {
				goesOn()
			}
		case <-slow:
			// The server takes the cancel once it holds the lock it
			// waits for, which another may hold.
			words.slow.say(log, report.WarnLevel)
		case <-sigs:
			if interrupted {
				cancel()
				<-done
				return 130
			}
			interrupted = true
			w.Close()
			if live() {
				goesOn()
			} else {
				// Under way: the error is the end's.
				words.cancelling.say(log, report.WarnLevel)
				slow = time.After(5 * time.Second)
			}
		}
	}
	silence.Stop()
	if interrupted && !live() {
		if words.cancelled.msg != "" && res.code != 0 {
			words.cancelled.say(log, report.ErrorLevel)
		}
		return 130
	}
	// Lost, it may have lost its answer on the way (at); a failure had its answer.
	end, lost := words.before, words.before
	if live() {
		end, lost = words.after, words.after
		if !switched.Load() && words.at.left != "" {
			lost = words.at
		}
	}
	if res.err == nil {
		sayEnded(log, t, words.what, res.code, lost, end, erred.Load() || interrupted || taken.Taken(), words.outcome)
	}
	if interrupted && !said {
		words.hadGone.say(log, report.WarnLevel)
	}
	if res.err != nil {
		return stop(res.err)
	}
	return res.code
}

// keepWord is a snapshots' keep as config.yaml writes it: a number, or all.
func keepWord(keep int) string {
	if keep == remote.KeepAll {
		return "all"
	}
	return strconv.Itoa(keep)
}

// serverResolves says whether a server named alone reaches a host: a login, a domain, an
// address or a port in it, a host ssh's config names (ssh -G gives another hostname, which it
// gives in lowercase), else one lookup finds within a moment. Read on this machine: it never
// connects.
// effective and lookup are ssh -G's reading (remote.SSHEffective) and the resolver's
// (net.Resolver.LookupHost): the caller's, a test's own.
func serverResolves(server string, effective func(string) (map[string]string, error), lookup func(context.Context, string) ([]string, error)) bool {
	if strings.ContainsAny(server, "@.:[") {
		return true
	}
	if eff, err := effective(server); err == nil && eff["hostname"] != "" && !strings.EqualFold(eff["hostname"], server) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	addrs, err := lookup(ctx, server)
	return err == nil && len(addrs) > 0
}
