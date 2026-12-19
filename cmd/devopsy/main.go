// Command devopsy is a thin wrapper around `docker compose` for projects that
// keep their deployment in a .devopsy/ directory. See README.md.
//
// Rules: the Areas index in AGENTS.md.
package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/complete"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// Set at build time by GoReleaser.
var version = "dev"

// checkout is the checkout a build runs from, set at build time by scripts/devopsy, and by the
// tests: a build of it is replaced by its next run, never by --upgrade.
var checkout string

func main() {
	code := run()
	// The file a sync keeps once its session is gone, if any, with what its reader still holds.
	errOut.close()
	os.Exit(code)
}

func run() int {
	// The session's token, out of the environment before anything reads it or starts anything
	// (remote.ProofEnv): this devopsy's own lines are proven with it, and nothing it runs gets it.
	takeProof()
	// Whether this devopsy runs under another, before any project file loads: it then writes no
	// line of what it execs or reads (activity_exec.go).
	takeNested()
	takeCheckCodes()
	takeLoadKind()
	// This invocation's id, which every session it opens carries, and the door's client hands
	// the door for its lines (withOp): made before the docker name's dispatch, the door's client
	// of a compose word typed with no session. Each devopsy that opens a session makes its own,
	// and only a server's side reads its session's (activityLog).
	remote.Op = remote.NewOp()
	color := styleFor(os.Stderr).on
	args := os.Args[1:]
	// Before anything reads a project or the environment: every word here is a
	// project user's, on the deploy user's rights (door.go).
	// A project user's login shell, sshd's (a login's argv[0] starts with a dash).
	if strings.TrimPrefix(filepath.Base(os.Args[0]), "-") == filepath.Base(remote.DoorShell) {
		return runDoorShell(args)
	}
	if filepath.Base(os.Args[0]) == "docker" {
		report.SetDefault(report.New(errOut, color, 0))
		return runDocker(args)
	}
	// sshd's, before any login: nothing of a project or the network (authorizedkeys.go).
	if len(args) > 0 && args[0] == authorizedKeysFlag {
		return runAuthorizedKeys(args[1:])
	}
	if len(args) > 0 && (args[0] == doorFlag || args[0] == doorReadFlag) {
		report.SetDefault(report.New(errOut, color, 0))
		if args[0] == doorFlag {
			return runDoor(args[1:])
		}
		// Wherever the deploy user was is not this user's to read.
		_ = os.Chdir("/")
		return runDoorRead(args[1:])
	}
	// sudo matches a rule's arguments as one string, wildcards across words, so its
	// `--door *` takes one word that only starts like a door flag ("--door x"): never the
	// CLI under it, which would load the caller's project and run its programs as the deploy
	// user. And a project user's call through sudo is the door's alone, whatever its words.
	if len(args) > 0 && strings.HasPrefix(args[0], "--door") {
		report.SetDefault(report.New(errOut, color, 0))
		report.Error("refused: " + strconv.Quote(args[0]) + " is no flag of devopsy's")
		return 2
	}
	if who := os.Getenv("SUDO_USER"); who != "" && inDoorGroup(who) {
		report.SetDefault(report.New(errOut, color, 0))
		report.Error("refused: " + who + " goes through sudo to the door alone")
		return 2
	}

	// The command as typed, for the hints said in the sessions this devopsy opens: a session's
	// own when this one runs in one, so it stays the operator's through every hop.
	remote.Command = remote.OperatorCommand(os.Getenv, os.Args[1:])
	// -v or -vv, and --ssh-option, go before everything else, in any
	// order. -v is passed on through DEVOPSY_VERBOSE to nested devopsy
	// calls: project commands calling devopsy, and devopsy on servers;
	// --ssh-option through remote.SSHOptionsEnv, to nested calls only,
	// since a server's sessions to another are its own.
	var sshOptions []string
	var badSSHOption *cli.UsageError
	for {
		if len(args) > 0 && args[0] == cli.SSHOptionFlag && printFlagHelp(args, false) {
			return 0
		}
		n := cli.GlobalWord(args)
		if n == 0 {
			break
		}
		if n == 2 {
			sshOptions = append(sshOptions, args[1])
		} else {
			os.Setenv(cli.VerboseEnv, strconv.Itoa(len(args[0])-1))
		}
		args = args[n:]
	}
	if len(args) > 0 && args[0] == cli.SSHOptionFlag {
		badSSHOption = &cli.UsageError{Flag: cli.SSHOptionFlag, Needs: "<key=value>",
			Details:  []string{"it takes key=value, as ssh's -o does"},
			Remedies: []report.Remedy{report.Fix("give it as ssh's -o takes it, ForwardAgent=yes, say")}}
		if len(args) > 1 {
			badSSHOption.Word = args[1]
		}
	}
	if len(sshOptions) > 0 {
		if prev := os.Getenv(remote.SSHOptionsEnv); prev != "" {
			sshOptions = append(strings.Split(prev, "\n"), sshOptions...)
		}
		os.Setenv(remote.SSHOptionsEnv, strings.Join(sshOptions, "\n"))
	}
	verboseLevel := cli.VerboseLevel(os.Getenv(cli.VerboseEnv))
	// Everything devopsy says goes through report, on errOut: never a
	// broken pipe when the session that called a server's devopsy is
	// gone.
	l := report.New(errOut, color, verboseLevel)
	l.OnCode = codeSaid
	report.SetDefault(l)
	if badSSHOption != nil {
		return usage(nil, *badSSHOption)
	}
	if os.Getenv(hookStartEnv) != "" && !awaitHookStart() {
		report.Error("the data capability's hook did not run: the devopsy that started it could not record it, or is gone")
		return 1
	}

	// These need no directory: they work anywhere, even where the working
	// directory cannot be read (another user's, as root's is for a deploy
	// user).
	if len(args) > 0 {
		// A flag's help needs no target, project or server: before
		// anything the flag checks.
		if printFlagHelp(args, false) {
			return 0
		}
		if err := deployUserStep(args[0], asProjectUserStep); err != nil {
			return failErr(err)
		}
		switch args[0] {
		case "--version":
			if len(args) > 1 {
				return usage(nil, cli.UsageError{Flag: "--version", Word: args[1]})
			}
			fmt.Printf("devopsy %s\n", version)
			fmt.Println(dockerVersion())
			if out, err := exec.Command("docker", "compose", "version", "--short").Output(); err == nil {
				fmt.Printf("docker compose %s\n", strings.TrimSpace(string(out)))
			} else {
				fmt.Println("docker compose: not available")
			}
			// buildx answers with its module and commit around the version.
			if out, err := exec.Command("docker", "buildx", "version").Output(); err == nil && versionOf(string(out)) != "" {
				fmt.Printf("docker buildx %s\n", versionOf(string(out)))
			} else {
				fmt.Println("docker buildx: not available")
			}
			return 0
		case "--upgrade":
			return runUpgrade(args[1:])
		case upgradeCheck:
			return runUpgradeCheck()
		case builderIdleFlag:
			return runBuilderIdle(args[1:])
		case "--completion":
			return runCompletion(args[1:])
		case "--ai-skill":
			return runAISkill(args[1:])
		case "--probe":
			return runProbe(args[1:])
		case "--ssh-keys-generate":
			return runSSHKeysGenerate(nil, args[1:])
		case howto.Flag:
			return runHowto(args[1:], os.Stdout)
		case "--release-settings":
			return runReleaseSettings(args[1:])
		case remote.DeployUserCheckFlag:
			return runDeployUserCheck()
		case remote.DeployUserOtherFlag:
			return runDeployUserOther(args[1:])
		case remote.MntReadyFlag:
			return runMntReady(args[1:])
		case remote.FreeUIDsFlag:
			return runFreeUIDs(args[1:])
		case remote.ServerFactsFlag:
			return runServerFacts()
		case remote.ActivityReadFlag:
			return runActivityRead(args[1:])
		case remote.ActivityWriteFlag:
			return runActivityWrite(args[1:])
		case remote.ProjectUsersFlag:
			return runProjectUsersStep(args[1:])
		case remote.ServerSetupFlag:
			return runServerSetupStep(args[1:])
		case remote.GCStepFlag:
			return runGCStep(args[1:])
		case remote.RebootStepFlag:
			return runRebootStep(args[1:])
		case remote.ShutdownStepFlag:
			return runShutdownStep(args[1:])
		case remote.ShutdownGateFlag:
			return runShutdownGate(args[1:])
		case remote.ServerReadyFlag:
			return runServerReady(args[1:])
		case remote.SyncKeyFlag:
			return runSyncKey(args[1:])
		case remote.SyncChildFlag:
			return runSyncChild(args[1:])
		case "--server-info":
			return runServerInfo(nil, args[1:])
		case "--activity":
			return runActivity(nil, args[1:])
		case imagesFlag:
			return runImages(args[1:])
		case remote.WatchSessionFlag:
			return runWatchSession(args[1:])
		case remote.StdinGuardFlag:
			return runStdinGuard()
		case remote.ReleaseIDFlag:
			return runReleaseID(args[1:])
		case remote.RunStepFlag:
			return runStep(args[1:])
		case remote.SayFlag:
			return runSay(args[1:])
		case remote.UtilImageFlag:
			return runUtilImage()
		case remote.EndProjectUserFlag:
			return runEndProjectUser(args[1:])
		case remote.EndUIDFlag:
			return runEndUID(args[1:])
		case door.RelayFlag:
			return runForwardRelay(args[1:])
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return failErr(err)
	}

	// Built-ins are flags, so they never clash with project commands or
	// docker compose commands, which are words.
	if len(args) > 1 && (args[0] == "--help" || args[0] == "-h") {
		return usage(nil, cli.UsageError{Flag: args[0], Word: args[1], Usage: "--help"})
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		projectDir, _ := cli.FindProjectDir(cwd)
		fmt.Print(styleFor(os.Stdout).help(cli.Usage(projectDir)))
		return 0
	}
	if args[0] == complete.Flag {
		return runComplete(cwd, args[1:])
	}
	// A .devopsy/ that is not this user's to run refuses every command past help and
	// completion, which run nothing of it, here once: a command that looks for a project and
	// finds none would otherwise go on as if there were none.
	if _, err := cli.FindProjectDir(cwd); cli.ProjectRefused(err) {
		return failErr(err)
	}
	if args[0] == "--debug" {
		return runDebug(cwd, args[1:])
	}
	if args[0] == "--environments" {
		return runEnvironments(cwd, args[1:])
	}
	if args[0] == "--init" {
		return runInit(cwd, args[1:])
	}
	if args[0] == cli.PrepareReleaseFlag {
		return runPrepareRelease(cwd, args[1:])
	}
	if args[0] == cli.CheckNamesFlag {
		if len(args) != 2 {
			return usage(nil, cli.WordsError(cli.CheckNamesFlag, args[1:], "<environment directory>"))
		}
		// A conflict is their refusal; what compose cannot read they leave to the release's up,
		// and a load that failed is the check's failure of its kind.
		err := cli.ProjectConflict(cwd, args[1], os.Environ())
		if err == nil {
			err = cli.NetworkConflicts(cwd, os.Environ())
		}
		if err != nil {
			return failCheck(err)
		}
		return 0
	}
	// A sync's parts on servers, run by its sessions (cmd/devopsy/sync.go).
	switch args[0] {
	case cli.CheckMountsFlag:
		return runCheckMounts(cwd, args[1:])
	case cli.CheckImagesFlag:
		return runCheckImages(cwd, args[1:])
	case remote.CheckStartFlag:
		return runCheckStart(cwd, args[1:])
	case cli.EnvTraceFlag:
		return runEnvTrace(cwd, args[1:])
	case cli.MntOwnersFlag:
		return runMntOwners(cwd, args[1:])
	case cli.SyncPushFlag:
		return runSyncPush(cwd, args[1:])
	case cli.SyncExecFlag:
		return runSyncExec(args[1:])
	case cli.SyncServicesFlag:
		return runSyncServices(cwd, args[1:])
	case cli.DestroyDataFlag:
		return runDestroyData(cwd, args[1:])
	case cli.ReleaseStepsFlag:
		return runReleaseSteps(cwd, args[1:])
	case cli.ReleaseInheritFlag:
		return runReleaseInherit(cwd, args[1:])
	case remote.SnapshotStepFlag:
		return runSnapshotStep(cwd, args[1:])
	case remote.StatusFactsFlag:
		return runStatusFacts(cwd, args[1:])
	case remote.ForwardServeFlag:
		return runForwardServe(cwd, args[1:])
	}
	updateNotice()
	if strings.HasPrefix(args[0], "@") {
		return runRemote(cwd, args, verboseLevel)
	}

	if args[0] == "--status" {
		return runStatus(cwd, args[1:])
	}
	switch args[0] {
	case "--release":
		return runLocalRelease(cwd, args[1:])
	case "--destroy":
		return runLocalDestroy(cwd, args[1:])
	case "--reload":
		return runLocalReload(cwd, args[1:])
	case cli.ExportFlag:
		return runExport(cwd, args[1:])
	case cli.ImportFlag:
		return runImport(cwd, args[1:])
	}

	// devopsy's flags for servers, used without a target. One that needs only a server
	// (cli.ServerScope) asks for one; in a session on a server, its address, run from the
	// operator's machine: it runs over SSH, never on the machine it is typed on.
	if slices.Contains(cli.RemoteOnly, args[0]) {
		// The checkout's own targets: its environments and the aliases whose source it is
		// (another checkout's would act on another project), named in words, since which has
		// a server is unknown here.
		var names []string
		projectDir, _ := cli.FindProjectDir(cwd)
		for _, t := range remote.Targets(projectDir) {
			if !t.User || t.Source != "" && t.SourceDir() == filepath.Dir(projectDir) {
				names = append(names, "@"+t.Name)
			}
		}
		need, fix := "a target", report.Fix("name the target before it "+report.Example("@vm1:prod"))
		if len(names) > 0 {
			fix = report.Fix("name one of this project's: " + strings.Join(names, ", "))
		}
		if slices.Contains(cli.ServerScope, args[0]) {
			need = "a server"
			if len(names) == 0 {
				fix = report.Fix("name the server before it " + report.Example("@vm1:"))
			}
			if server := sessionServer(); server != "" {
				fix = report.Fix("run it "+vocab.Operator.From+", by this server's address:", "devopsy @"+server+" "+args[0])
			}
		}
		return failErr(&cli.ExitError{Code: cli.UsageCode, Err: &report.Failure{Msg: args[0] + " needs " + need, Remedies: []report.Remedy{fix}}})
	}

	plan, err := cli.Build(cwd, args, os.Environ())
	tellLoadKind(err)
	// A typed command's Build comes before anything it changes: a wait in its load that gave up
	// (a uid claim's, the door's) is a give-up.
	err = lockGaveUp(err)
	var exitErr *cli.ExitError
	var output *cli.Output
	switch {
	case errors.As(err, &output):
		// What prints an environment's values on a target is a read, written before it prints.
		if output.Read != nil {
			execLine(&cli.Plan{Did: output.Read, Dir: output.Dir})
		}
		fmt.Print(output.Text)
		return 0
	case errors.As(err, &exitErr):
		if args[0] == "--missing-vars" {
			// A check a release's script runs: its refusal and a wait told apart.
			return failCheck(err)
		}
		// Its code, a refusal the door said above its outcome alone (saidAbove).
		return failErr(exitErr)
	case err != nil:
		return failErr(err)
	}

	for _, line := range plan.Verbose {
		report.Debug(line)
	}
	path := plan.Path
	if path == "docker" {
		if path, err = exec.LookPath("docker"); err != nil {
			report.Error("docker not found in PATH")
			return 127
		}
	}
	// Compose's own help, as devopsy's: "docker compose up" is "devopsy up"
	// here, since the files are devopsy's to add. No notice: nothing runs.
	if plan.Path == "docker" && len(plan.Args) > 1 && plan.Args[1] == "compose" && composeAsksHelp(plan.Args[2:]) {
		cmd := exec.Command(path, plan.Args[1:]...)
		cmd.Env = plan.Env
		out, err := cmd.CombinedOutput()
		fmt.Print(strings.ReplaceAll(string(out), "docker compose", "devopsy"))
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			return 1
		}
		return 0
	}
	// Docker makes a missing bind mount's directory root's: the owned
	// entries first (cli.MntOwnerLabel).
	if plan.Starts {
		if err := localMnt(cwd); err != nil {
			return failErr(err)
		}
	}
	if plan.StartsInRelease {
		if err := checkStartBinds(cwd); err != nil {
			return failErr(err)
		}
	}
	// A project user's start takes its locks at the door, which holds the claims.
	var startLocks []*uids.Lock
	if d := plan.Did; d != nil {
		askedDid = cmp.Or(d.Verb, d.Kind)
	}
	if plan.StartsUIDs && !behindDoor() {
		if startLocks, err = holdStartLocks(plan); err != nil {
			return failErr(err)
		}
	}
	if notice := plan.Notice; notice != "" {
		if verboseLevel > 1 && plan.NoticeFull != "" {
			notice = plan.NoticeFull
		}
		report.Debug(notice)
	}
	if err := keepAcrossExec(startLocks); err != nil {
		return failErr(err)
	}
	// Last before the exec, past the start locks: a wait for them given up writes no line of
	// a command that never ran.
	execLine(plan)
	// A project's file gets the session's token at a descriptor, compose nothing; a project
	// user's docker, the door's client, the token as its variable (dockerEnv).
	var proof *os.File
	if plan.Path == "docker" {
		plan.Env = dockerEnv(path, plan.Env)
	} else {
		plan.Env, proof = handProof(plan.Env)
	}
	// Replace this process, so signals and the terminal go straight to the
	// command, as with the shell version's exec.
	err = syscall.Exec(path, plan.Args, plan.Env)
	// The locks' and the token's descriptors stay open up to the exec: unreachable before it,
	// the collector could close them first, and compose would run without them.
	runtime.KeepAlive(startLocks)
	// A script without a shebang: run it with sh, as a shell's exec would.
	if errors.Is(err, syscall.ENOEXEC) {
		err = syscall.Exec("/bin/sh", append([]string{"/bin/sh"}, plan.Args...), plan.Env)
	}
	runtime.KeepAlive(proof)
	report.Fail(fmt.Errorf("%s: %w", plan.Args[0], err))
	return 126
}

// dockerVersion is the docker client's version and, when the daemon answers,
// the server's: they differ when DOCKER_HOST or a context points elsewhere.
func dockerVersion() string {
	// docker version exits 1 without a daemon, but still prints the client.
	out, _ := exec.Command("docker", "version", "--format", "{{.Client.Version}}|{{if .Server}}{{.Server.Version}}{{end}}").Output()
	client, server, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	switch {
	case client == "":
		return "docker: not available"
	case server == "":
		return "docker " + client + " (daemon not reachable)"
	case server == client:
		return "docker " + client
	}
	return "docker " + client + " (server " + server + ")"
}

// inDoorGroup says whether the user who is in the project users' group (remote.DoorGroup):
// one whose call through sudo is the door's alone. A user or group not found is none.
func inDoorGroup(who string) bool {
	u, err := user.Lookup(who)
	if err != nil {
		return false
	}
	g, err := user.LookupGroup(remote.DoorGroup)
	if err != nil {
		return false
	}
	ids, err := u.GroupIds()
	return err == nil && slices.Contains(ids, g.Gid)
}

// printFlagHelp prints the help of the flag args start with when its words
// ask for it (cli.HelpAsked: devopsy [@<target>] <flag> [<words>] --help),
// addressed or not, and reports whether it did. --debug's without a target is
// about this machine's config (cli.DebugHelp).
func printFlagHelp(args []string, addressed bool) bool {
	if !cli.HelpAsked(args) {
		return false
	}
	h := cli.RemoteCommandHelp[args[0]]
	if args[0] == "--debug" && !addressed {
		h = cli.DebugHelp
	}
	fmt.Print(styleFor(os.Stdout).help(h))
	return true
}
