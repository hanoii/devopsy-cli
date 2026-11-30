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
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/update"
)

// releaseFlags are the flags that release to a target or roll it back
// (runRemoteRelease), by name: --releases and --release-steps are none.
var releaseFlags = []string{"--release", "--release-sync", "--release-no-sync", "--rollback"}

// runRemote handles `devopsy @target ...`.
func runRemote(cwd string, args []string, color bool, verbose int) int {
	// Outside a project only aliases exist.
	projectDir, _ := cli.FindProjectDir(cwd)
	// The project's .env can name the server and instance (DEVOPSY_SERVER,
	// DEVOPSY_INSTANCE).
	var projectEnv func(string) (string, bool)
	env := cli.NewEnv(os.Environ())
	if projectDir != "" {
		if err := cli.LoadDotenv(env, filepath.Join(projectDir, ".env")); err != nil {
			return fail(err.Error())
		}
		projectEnv = env.Lookup
	}
	remote.Color = color
	if term.IsTerminal(int(os.Stderr.Fd())) {
		// A terminal of unknown size (one script gave us) is still one.
		w, h, err := term.GetSize(int(os.Stderr.Fd()))
		if err != nil || w <= 0 || h <= 0 {
			w, h = 80, 24
		}
		remote.TTY = fmt.Sprintf("%d %d", w, h)
	}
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
				Msg:     addr + " is no environment or alias of this project; as a server, " + args[1] + " needs an environment",
				Details: []string{err.Error()}}}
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
		code, err := remote.SSH(t, script, stdin, nil, tty)
		if err != nil {
			return fail(err.Error())
		}
		return code
	}

	if release {
		return runRemoteRelease(cwd, t, projectName, projectDir, projectEnv, args, color)
	}

	switch args[0] {
	case "--shell-host":
		// What runs in a shell is the operator's typing, never the command that opened it: a
		// hint there to run it again would open another shell.
		remote.Command = ""
		root := len(args) == 2 && args[1] == "--root"
		if len(args) > 1 && !root {
			u := cli.UsageError{Flag: "--shell-host", Word: args[1], Remedies: []report.Remedy{report.Fix("for one command:", "devopsy @"+targetRef(t)+" <command>")}}
			if args[1] == "--root" {
				u.Flag, u.Word = "--shell-host --root", args[2]
			}
			return usage(t, u)
		}
		if root {
			// -l comes before the destination, so it wins over its user@
			// and ~/.ssh/config's User.
			code, err := remote.SSHWith(t, []string{"-l", "root"}, remote.RootUserShellScript(), nil, nil, tty, nil)
			if err != nil {
				return fail(err.Error())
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
		return listEnvironments(t.Project, []string{t.Host}, color)

	case "--upgrade":
		switch {
		case len(args) > 2:
			return usage(t, cli.UsageError{Flag: "--upgrade " + args[1], Word: args[2]})
		case len(args) == 2 && !update.IsTag(args[1]):
			return usage(t, cli.UsageError{Flag: "--upgrade", Word: args[1], Details: []string{"it takes a release tag, like v0.9.0"}})
		}
		return ssh(remote.UpgradeScript(args[1:]), nil, tty)

	case "--match-server-version":
		return runMatchServerVersion(t, args[1:], color)

	case "--ssh-config":
		if len(args) > 1 {
			return usage(t, cli.UsageError{Flag: "--ssh-config", Word: args[1]})
		}
		// ssh -G only reads config; without it the block has no "Now" lines.
		effective, _ := remote.SSHEffective(t.Host)
		fmt.Print(remote.SSHConfig(t, effective))
		return 0

	case "--vars", "--vars-project", "--vars-instance":
		// A user-level target belongs to no project: its values never come
		// from the .env of whatever project devopsy runs in.
		lookup := os.LookupEnv
		if !t.User && projectEnv != nil {
			lookup = projectEnv
		}
		return runVars(t, args[0], args[1:], lookup, color)

	case "--releases":
		return runReleases(t, projectName, args[1:], color)

	case "--destroy":
		return runDestroy(t, projectName, args[1:], color)

	case "--snapshot":
		return runSnapshot(t, projectName, args[1:], color)

	case "--snapshots":
		return runSnapshots(t, projectName, args[1:], color)

	case "--reload":
		return runReload(t, projectDir, projectEnv, projectName, args[1:])

	case "--sync", "--reset":
		return runSync(t, projectDir, projectEnv, projectName, args[0] == "--reset", args[1:], color)

	case "--inherit":
		return runInherit(t, projectDir, projectEnv, projectName, args[1:], color)

	case cli.ExportFlag:
		return runRemoteExport(t, projectName, args[1:], color)

	case cli.ImportFlag:
		return runRemoteImport(t, projectName, args[1:], color)

	case "--ssh-keys":
		return runSSHKeys(t, args[1:], color)

	case "--ssh-keys-generate":
		return runSSHKeysGenerate(t, args[1:], color)

	case "--project-users":
		return runProjectUsers(t, args[1:])

	case "--server-info":
		return runServerInfo(t, args[1:])

	case "--server-setup":
		return runServerSetup(t, args[1:])

	case "--gc":
		return runGC(t, args[1:])

	case "--reboot":
		return runReboot(t, args[1:])

	case "--status":
		return runRemoteStatus(t, args[1:], color)

	case "--log":
		if len(args) > 2 || (len(args) == 2 && strings.HasPrefix(args[1], "-")) {
			return usage(t, cli.WordsError("--log", args[1:], "[<release id>]"))
		}
		prefix := ""
		if len(args) == 2 {
			prefix = args[1]
		}
		var out bytes.Buffer
		code, err := remote.SSH(t, remote.LogReadScript(t, prefix), bytes.NewReader(nil), &out, false)
		if err != nil {
			return fail(err.Error())
		}
		_, _ = os.Stdout.Write(joinLogs(out.Bytes()))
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
// one among them) is the command line's mistake, a usage error, wherever it is typed (the first
// argument, --from's value).
func typedTarget(load func(string, string, func(string) (string, bool)) (*remote.Target, error), projectDir, typed string, projectEnv func(string) (string, bool)) (*remote.Target, error) {
	t, err := load(projectDir, strings.TrimPrefix(typed, "@"), projectEnv)
	if errors.As(err, new(*remote.AddressError)) {
		err = &cli.ExitError{Code: cli.UsageCode, Err: err}
	}
	return t, err
}

// runRemoteRelease is @<target> --release, --release-sync, --release-no-sync
// and --rollback.
func runRemoteRelease(cwd string, t *remote.Target, projectName, projectDir string, projectEnv func(string) (string, bool), args []string, color bool) int {
	// --release-sync and --release-no-sync are releases that sync
	// whatever the child's state, or never; what is recorded, run and
	// said is a release.
	rollback := args[0] == "--rollback"
	syncFlag, noSync := args[0] == "--release-sync", args[0] == "--release-no-sync"
	kind := "release"
	if rollback {
		kind = "rollback"
	}
	// A rollback takes no --from, and --release-no-sync refuses one: it never syncs.
	w, done := readSyncWords(t, args[0], args[1:], !rollback && !noSync, func(a, next string) cli.UsageError {
		if noSync && a == "--from" {
			u := cli.UsageError{Flag: args[0], Word: a, Details: []string{"--release-no-sync never syncs"}}
			if next != "" && !strings.HasPrefix(next, "-") {
				u.Remedies = []report.Remedy{report.Fix("sync from it:", "devopsy @"+remote.HintAddress(t)+" --release-sync --from @"+strings.TrimPrefix(next, "@"))}
			}
			return u
		}
		return cli.UsageError{Flag: args[0], Word: a, Details: []string{fmt.Sprintf("what it runs is the environment's %s: steps in %s", kind, t.File)}}
	})
	if done >= 0 {
		return done
	}
	// Resolved with the other words, before any session.
	if done := w.loadFrom(t, projectDir, projectEnv); done >= 0 {
		return done
	}
	yes, from, fromT, accept := w.yes, w.from, w.fromT, w.accept
	if (syncFlag || from != "") && t.Parent == "" {
		flag := args[0]
		if from != "" {
			flag = "--from"
		}
		return fail(fmt.Sprintf("%s: @%s is not a child: environment %s has no parent: in %s", flag, targetRef(t), t.Name, cmp.Or(t.File, "the project's config")))
	}
	steps := t.Release
	if rollback {
		// What the server runs is the restored release's rollback:,
		// read there (ActivateScript); the checkout's gives only its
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
	phases := remote.RemotePhases(steps)
	if rollback {
		phases = remote.Phases{}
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
		rlog.Line(report.Line(report.InfoLevel, fmt.Sprintf("%s exited %d", what, code)))
		text := rlog.Text()
		rollback := id == ""
		if rollback {
			m := rollingBackTo.FindSubmatch(text)
			if m == nil {
				return code
			}
			id = string(m[1])
			text = append([]byte("\n"), text...)
		}
		if c, err := remote.SSHWith(t, nil, remote.LogSaveScript(t, id, rollback), bytes.NewReader(text), io.Discard, false, nil); err != nil || c != 0 {
			why := fmt.Sprint(c)
			if err != nil {
				why = err.Error()
			}
			report.Warn(fmt.Sprintf("could not save the %s log on the server (%s)", what, why))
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
		if code := session(imagesAccept(accept) + remote.ActivateScript(t, "", true, projectName, phases, nil)); code != 0 {
			return save("", code)
		}
		if code := local("after", remote.Commands(steps.After, false), ""); code != 0 {
			log.Error(fmt.Sprintf("an after step failed (%d): the rollback stays", code))
			return save("", 1)
		}
		total.Stop("rolled back @" + targetRef(t))
		return save("", 0)
	}

	// What the release uploads, listed before any session: build mode's
	// list is git's, so outside a repository it fails here, not after
	// the checks on the server.
	projectRoot := filepath.Dir(projectDir)
	files, err := remote.Files(projectRoot, t.Mode)
	if err != nil {
		return failErr(err, report.Fix("make it one, or release .devopsy/ only and pull images (mode: image):", "git init "+projectRoot))
	}

	// Variables named like secrets that secrets: does not list: the
	// compose files' and the environment's env:, asked about before
	// anything runs.
	names, err := cli.ComposeVariables(projectDir)
	if err != nil {
		return fail(err.Error())
	}
	readsUIDs := cli.ReadsUIDs(names)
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
	early := remote.WithAlsoNeeds(context.Background(), remote.ActivateScript(t, "0", false, projectName, phases, nil))
	// A project whose compose files read a uid needs a server that gives them.
	if readsUIDs {
		early = remote.WithAlsoNeeded(early, remote.UIDsFeature)
	}

	// A role taken by another compose project on the server fails before
	// anything is uploaded (--prepare-release checks it again, under the
	// release lock).
	if role, _, err := cli.ProjectRoles(projectDir); err != nil {
		return fail(err.Error())
	} else if role != "" {
		var out bytes.Buffer
		if code, err := remote.SSHContext(early, t, nil, remote.RoleHoldersScript(t, role), bytes.NewReader(nil), &out, false, nil); err != nil {
			return fail(err.Error())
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
		code, err := remote.SSHContext(early, t, nil, remote.InstanceExistsScript(t), bytes.NewReader(nil), &out, false, nil)
		if err != nil {
			return fail(err.Error())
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
	// The first line of the child's copy of its parent's server's
	// levels, read in this check, for its refresh below.
	var parentEnv *string
	if t.Parent != "" {
		var out bytes.Buffer
		code, err := remote.SSHContext(early, t, nil, remote.CurrentExistsScript(t, nil), bytes.NewReader(nil), &out, false, nil)
		if err != nil {
			return fail(err.Error())
		}
		if code != 0 {
			return code
		}
		cur := remote.ParseCurrent(out.String())
		parentEnv = &cur.ParentEnv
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
			msg := fmt.Sprintf("@%s's data is from a sync that did not complete, and nothing runs on it until one does: nothing changed", targetRef(t))
			if cur.Mark.IsImport() {
				msg = fmt.Sprintf("the import of %s into @%s did not complete, and nothing runs on its data until one does: nothing changed", cur.Mark.From, targetRef(t))
				fixes = remote.ImportFixes(remote.HintAddress(t), cur.Mark.From, true)
			} else if cur.Mark.IsRestore() {
				msg = fmt.Sprintf("the restore of snapshot %s into @%s did not complete, and nothing runs on its data until one does: nothing changed", cur.Mark.From, targetRef(t))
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
			if from != "" && !syncFlag && !first {
				return failErr(&report.Failure{Msg: fmt.Sprintf("--from: @%s has a release already, and --release only syncs a child's first one", targetRef(t)), Remedies: []report.Remedy{report.Fix("sync on any release:", fmt.Sprintf("devopsy @%s --release-sync --from @%s", remote.HintAddress(t), from))}})
			}
			if syncFlag || first {
				p := t.ParentTarget
				if fromT != nil {
					p = fromT
				} else if t.ParentErr != nil {
					return failParent(t, color, args[0])
				}
				if job, err = syncPreflight(t, p, projectName, false, &cur); err != nil {
					return failErr(fmt.Errorf("%w: nothing changed", err), report.Fix("release without the parent's data:", "devopsy @"+remote.HintAddress(t)+" --release-no-sync"))
				}
				job.first, job.from, job.fromAddr = first, from != "", from
				// A sync from another environment than its parent keeps what the child
				// inherits (inheritVars), a first release's over a leftover inherit.env included.
				job.inherited, job.flag = cur.Inherited, "--release-sync"
				if first {
					job.flag = "--release"
				}
				if err := job.checkInherited(early); err != nil {
					return failErr(err)
				}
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

	record := remote.NewRecord(projectRoot, t.Mode, time.Now())
	commit := record.Commit
	if v := t.Env["DEVOPSY_RELEASE_COMMIT"]; v != "" {
		commit = v
	}
	if code := local("before", remote.Commands(steps.Before, false), commit); code != 0 {
		return fail(fmt.Sprintf("a before step failed (%d): nothing changed on @%s", code, targetRef(t)))
	}
	// What a sync inherits, after the local before steps and before
	// the upload: a first release's into shared/inherit.env, so the
	// variables check finds it; a later one's into the pending file
	// the sync reads, moved into place once the copy is in; and its
	// copy of the parent's server's levels. A child's release that
	// does not sync copies those again, from where its last sync did.
	if job != nil {
		if err := inheritVars(context.Background(), job, rlog, color, !job.first, true); err != nil {
			if le := (inheritLossError{}); errors.As(err, &le) {
				return stop(le.f)
			}
			return stop(fmt.Errorf("inherit: %w: nothing released", err))
		}
	} else if t.Parent != "" {
		refreshParentEnv(context.Background(), t, projectDir, projectEnv, parentEnv, log)
	}
	src := record.Mode
	if record.Commit != "" {
		src += ", " + record.Branch + "@" + record.Commit[:min(10, len(record.Commit))]
		if record.Dirty {
			src += " with uncommitted changes"
		}
	}
	size, err := remote.Size(projectRoot, files)
	if err != nil {
		return stop(err)
	}
	total := log.Start(fmt.Sprintf("releasing to @%s (%s:%s): %d files, %s, %s",
		targetRef(t), t.Host, t.Path, len(files), humanBytes(size), src))
	for _, k := range t.KeepsOff() {
		if k.Kind == "release" {
			log.Say(report.WarnLevel, fmt.Sprintf("%s's snapshots: release: sets keep %s, and release snapshots are off there", t.Name, keepWord(k.Keep)),
				[]string{fmt.Sprintf("to turn them on, in %s: snapshots: {release: {enabled: true, keep: %s}}", cmp.Or(t.From["snapshots.release.keep"], "its config"), keepWord(k.Keep))})
		}
	}
	if t.Mode == remote.ModeImage && record.Dirty && remote.DirtyOutsideDevopsy(projectRoot) {
		log.Warn(fmt.Sprintf("uncommitted changes outside .devopsy/ are not released in image mode: images come from the registry (DEVOPSY_RELEASE_COMMIT=%s)",
			record.Commit[:min(10, len(record.Commit))]))
	}

	// The upload's progress, on a terminal only; the log gets its
	// summary.
	var progressOut io.Writer
	if term.IsTerminal(int(os.Stderr.Fd())) {
		progressOut = os.Stderr
	}
	progress := newUploadProgress(progressOut, color, size)
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(remote.Pack(pw, projectRoot, files, map[string][]byte{
			remote.RecordFile:    record.JSON(),
			remote.TargetEnvFile: targetEnv(t, projectName, record.Commit),
		}, progress.add))
	}()
	// What the server says (a refusal, an error) starts on a line of
	// its own, and no redraw follows it.
	var errOut io.Writer = os.Stderr
	var colored *report.ColorWriter
	if remote.Color {
		colored = report.Colorize(os.Stderr)
		errOut = colored
	}
	// Interrupted, the session ends: what the upload left (its .tmp)
	// goes with the next release.
	upCtx, upStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
	upSession := remote.WithAlsoNeeds(remote.WithGate(remote.WithoutInterrupt(upCtx)), remote.ActivateScript(t, "0", false, projectName, phases, syncOpts))
	if readsUIDs {
		upSession = remote.WithAlsoNeeded(upSession, remote.UIDsFeature)
	}
	// Its stderr alone is logged: its stdout is the server's answer, a result.
	code, err := remote.SSHStreams(upSession, t, nil, remote.HeartbeatLine()+remote.UploadScript(t, job != nil), pr, &idOut, io.MultiWriter(progress.before(errOut), rlog), false, nil)
	id := strings.TrimSpace(idOut.String())
	pr.Close()
	upInterrupted := upCtx.Err() != nil
	upStop()
	if colored != nil {
		colored.Flush()
	}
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
	if job == nil {
		if code := session(imagesAccept(accept) + remote.ActivateScript(t, id, false, projectName, phases, nil)); code != 0 {
			return save(id, code)
		}
	} else {
		log.Info(fmt.Sprintf("syncing @%s's data into it before its run step (--release-no-sync skips it)", targetRef(job.parent)))
		flag := "--release-sync"
		if job.first {
			flag = "--release"
		}
		script := imagesAccept(accept) + remote.ActivateScript(t, id, false, projectName, phases, job.sameServer(&remote.SyncOptions{From: job.parent.Address, Inherit: !job.first && len(job.inherit) > 0, ID: job.id, Images: job.images, NoInherit: len(job.inherit) == 0, Again: job.again(flag), FromOther: job.inheritFrom()}))
		if code := runSyncSession(job, script, true, rlog, color); code != 0 {
			return save(id, code)
		}
	}
	if code := local("after", remote.Commands(steps.After, false), commit); code != 0 {
		log.Error(fmt.Sprintf("an after step failed (%d): the release stays", code))
		return save(id, 1)
	}
	total.Stop("released " + id)
	return save(id, 0)
}

// failParent reports a child whose parent could not be resolved
// (ParentErr), with the way around it: a release without the parent's
// data, then a sync from an address.
func failParent(t *remote.Target, color bool, flag string) int {
	return failErr(t.ParentErr,
		report.Fix("name "+t.Parent+"'s address for this release:", "devopsy @"+remote.HintAddress(t)+" "+flag+" --from "+parentGuess(t)),
		report.Fix("release without "+t.Parent+"'s data for now, and sync it whenever you are ready:", "devopsy @"+remote.HintAddress(t)+" --release-no-sync", "devopsy @"+remote.HintAddress(t)+" --sync --from "+parentGuess(t)))
}

// parentGuess is the parent's address on the child's server, for a hint
// to copy: often right, and the user's to change.
func parentGuess(t *remote.Target) string {
	if t.Instance != "" {
		return "@" + t.Host + ":" + t.Instance + "/" + t.Parent
	}
	return "@" + t.Host + ":" + t.Parent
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
	// words: whether the step's word is checked, a remote before step's running in the
	// current release, with its commands.
	check := func(set stepSet, what, step string, onTarget, words bool) error {
		args := stepCommand(remote.StepArgs(step))
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return nil
		}
		if !slices.Contains(cmds, args[0]) {
			if why := cli.StepWordError(projectDir, args[0], os.Environ()); why != "" && words {
				where := t.Name + "'s " + set.key + ":"
				if from := t.From[set.key]; from != "" {
					where += ", from " + from
				}
				return &report.Failure{Msg: what + " " + why, Details: []string{where}}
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

// stepCommand is a step's arguments from its command word on: past -v and
// -vv, the only flags devopsy takes before one (main).
func stepCommand(args []string) []string {
	for len(args) > 0 && (args[0] == "-v" || args[0] == "-vv") {
		args = args[1:]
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
// (remote.TargetEnvFile, beside its code/). commit is the release's git
// commit, if any.
func targetEnv(t *remote.Target, projectName, commit string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by devopsy from the %q environment in config.yaml. Do not edit:\n", t.Name)
	fmt.Fprintf(&b, "# change config.yaml and release again, or override in .env.\n")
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
	// rollback, runs its own image.
	if commit != "" && t.Env["DEVOPSY_RELEASE_COMMIT"] == "" {
		b.WriteString(cli.DotenvLine("DEVOPSY_RELEASE_COMMIT", commit) + "\n")
	}
	keys := make([]string, 0, len(t.Env))
	for k := range t.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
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
func runDestroy(t *remote.Target, projectName string, args []string, color bool) int {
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
		code, err := remote.SSHContext(remote.WithAlsoNeeds(context.Background(), remote.DestroyScript(t, projectName)), t, nil, remote.SnapshotsScript(t, projectName), bytes.NewReader(nil), &out, false, nil)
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
	code, err := remote.SSHContext(remote.WithGate(context.Background()), t, nil, remote.DestroyScript(t, projectName), strings.NewReader(remote.AckInput), nil, false, nil)
	if err != nil {
		return failErr(err)
	}
	if code == sshLost {
		lostRerun(t, "the destroy may have stopped halfway there", "--destroy")
	}
	if code != 0 {
		return code
	}
	return purgeLeftovers(t, purge, terminal, color)
}

// purgeLeftovers deals with the project's and instance's .env and their
// directories once --destroy left no environment in them: removed with
// --purge or a yes at the terminal, else a warning saying how.
func purgeLeftovers(t *remote.Target, purge, terminal bool, color bool) int {
	var out bytes.Buffer
	if code, err := remote.SSH(t, remote.LeftoverScript(t, false), bytes.NewReader(nil), &out, false); err != nil || code != 0 {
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
	code, err := remote.SSH(t, remote.LeftoverScript(t, true), bytes.NewReader(nil), nil, false)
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

// liveWords are what liveSession says of what it runs: a release, a
// snapshot's take.
type liveWords struct {
	// goesOn is said once interrupted past the point of no return,
	// cancelling when interrupted before it, slow when the server takes
	// a while to cancel, lostAfter and lostBefore when the connection is
	// lost, hadGone when it had passed that point already; cancelled, when set, once the
	// cancel is done (a cancel whose server says its end itself has none).
	goesOn, cancelling, slow, lostAfter, lostBefore, hadGone, cancelled utterance
	// erred, when set, is set once an error of the server's reached the operator.
	erred *atomic.Bool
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
		goesOn:     goesOnSays(t, kind, "past the switch", logs),
		cancelling: says("interrupted: cancelling the " + kind + " on @" + targetRef(t)),
		cancelled:  says("interrupted: the " + kind + " on @" + targetRef(t) + " is cancelled, and nothing live changed there"),
		slow:       utterance{msg: "the server is cancelling it, first waiting for the release lock if another release holds it", details: []string{leavesNow}},
		// Killed there, it never ends: --status names it (cut).
		lostAfter:  says(lostSays(t, "at or after the switch", "the "+kind+" was at or past its switch there"), logs, remote.SeeHint(targetRef(t), "whether it was cut off", "--status")),
		lostBefore: says(lostSays(t, "before the switch", "nothing went live there"), remote.SeeHint(targetRef(t), "its releases", "--releases")),
		hadGone:    says("it had switched already, and went on", logs),
	}
}

// liveSession runs script on t's server as an activation runs, with
// keepalives (a quiet run step over a dead connection would wait for
// TCP), never on a terminal: its stdin is a pipe devopsy keeps open
// (remote.WatchEnv), which the server watches, and devopsy takes Ctrl-C
// itself (ssh ignores it), the same at a terminal and in CI. The first
// closes the pipe, which before the point of no return (the script's
// SwitchMarker: a release's switch, a take's stopped pass) cancels it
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
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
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
	var past atomic.Bool
	live := past.Load
	sctx := remote.WithBeat(remote.WithLive(remote.WithoutInterrupt(ctx), &past), w)
	if words.erred != nil {
		sctx = remote.WithErrorSeen(sctx, words.erred)
	}
	go func() {
		code, err := remote.SSHContext(sctx, t, nil, remote.WatchEnv+"=1\n"+remote.HeartbeatLine()+script, r, nil, false, rlog)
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
	if interrupted && !live() {
		if words.cancelled.msg != "" && res.code != 0 {
			words.cancelled.say(log, report.ErrorLevel)
		}
		return 130
	}
	if res.err == nil && res.code == sshLost {
		if live() {
			words.lostAfter.say(log, report.ErrorLevel)
		} else {
			words.lostBefore.say(log, report.ErrorLevel)
		}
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
