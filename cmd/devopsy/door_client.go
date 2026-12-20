package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/sirupsen/logrus"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The project user's side of the door: what it finds as `docker` (a link to devopsy,
// runDocker) renders a compose file with its own rights and asks through sudo. The
// deploy user's side is door.go, and its rules internals/door.md.

const (
	doorFlag     = "--door"
	doorReadFlag = "--door-read"
	dockerSocket = "/var/run/docker.sock"
)

// reachesDocker says whether this user has Docker of its own: then it has no door. The deploy
// user its record names has, its socket there or not: with Docker down, the door it would go
// through is its own, which sudo then asks a password for.
func reachesDocker() bool {
	if os.Getenv("DOCKER_HOST") != "" || syscall.Access(dockerSocket, 2) == nil {
		return true
	}
	h := deployUserHost()
	name, _, err := deployUserRecord(h)
	return err == nil && name != "" && name == loginOn(h).name
}

// behindDoor says whether this user's docker is the door: the docker it
// finds is devopsy (runDocker), and it has no Docker of its own.
func behindDoor() bool { return doorClient("docker") }

// doorClient says whether docker, a name PATH finds or a path, is the door's client: devopsy
// itself, links resolved, for a user with no Docker of its own.
func doorClient(docker string) bool {
	found, err := exec.LookPath(docker)
	if err != nil || reachesDocker() {
		return false
	}
	self := selfPath()
	a, err := filepath.EvalSymlinks(found)
	return self != "" && err == nil && a == self
}

// devopsyPath is what sudo's rules name and what a project user asks sudo to run: this
// binary's own path, links resolved, which add's devopsy and a project user's are, being one
// file, whatever either's PATH finds first (devopsy upgrades in place, at the same path).
func devopsyPath() string {
	if p := selfPath(); p != "" {
		return p
	}
	return "/usr/local/bin/devopsy"
}

// sudoArgs are sudo's arguments to run devopsy with flag as another user, the door under its
// own group (remote.DoorRunGroup), which the firewall covers.
func sudoArgs(as, flag string, args ...string) []string {
	head := []string{"-n", "-u", as}
	if flag == doorFlag {
		head = append(head, "-g", remote.DoorRunGroup)
	}
	return append(append(head, devopsyPath(), flag), args...)
}

// doorCommand is the door asked as the deploy user through sudo (--door), the one way every
// call of a project user's starts it: a hand-over, a question.
func doorCommand(args ...string) (*exec.Cmd, error) {
	deploy, err := deployUser()
	if err != nil {
		return nil, fmt.Errorf("who is the deploy user: %w", err)
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return nil, fmt.Errorf("a project user's docker goes through sudo: %w", err)
	}
	return exec.Command(sudo, sudoArgs(deploy, doorFlag, args...)...), nil
}

// doorRead is a read as the project user who (--door-read), the one way any caller starts
// it: in a session of its own, with no controlling terminal, since its process is that
// user's to trace, and in the caller's session it would hold the caller's terminal (an
// admin's, under --server-info) to read and type into. It reads no terminal.
func doorRead(who string, args ...string) *exec.Cmd {
	c := exec.Command("sudo", sudoArgs(who, doorReadFlag, args...)...)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return c
}

// doorAskWait bounds a project user's wait for the door's answer to an ask: the door's own
// waits for a lock end within waitBound, and a minute more covers sudo, its checks and what
// it does once it holds the lock.
const doorAskWait = waitBound + time.Minute

// doorAnswered asks the door args, the one way every ask of it goes (a hand-over,
// doorHandOver, becomes the command it runs instead): through doorAnswer, at most max bytes
// and nothing after within, the door's own lines passed on to stderr as it said them when say
// is set. A question whose failure has a plain way on is asked quietly (say unset), its
// failure being every server with no door: what a door asked so said of its refusal is kept
// in the error (report.Said), for the caller that says it to pass on as it is (sayDoorRefusal).
func doorAnswered(say bool, max int, within time.Duration, args ...string) ([]byte, error) {
	c, err := doorCommand(args...)
	if err != nil {
		return nil, err
	}
	// In the caller's process group, never one of its own (ownGroup): the caller's ends (a
	// Ctrl-C, a session's watcher ending a cut release's group) reach sudo as they reach the
	// caller, and sudo passes them on to the door, which ends what it runs (a vet), as at the
	// bound, where sudo alone is ended (killGroupAfter).
	c.SysProcAttr = &syscall.SysProcAttr{}
	if say {
		// As the door says them: its lines proven with the session's token, which sudo's rule
		// keeps for it (doorKept).
		c.Env, c.Stderr = withOp(proofEnv(os.Environ())), errOut
		return doorAnswer(c, max, runAlone(within))
	}
	// Held: with a token of this client's own, so only the lines the door proved are said on
	// as devopsy's, never words the door passed on from what it ran.
	var r *report.ProofReader
	var said *report.Held
	c.Env, r, said = report.Holding(os.Environ(), true)
	c.Env, c.Stderr = withOp(c.Env), r
	out, err := doorAnswer(c, max, runAlone(within))
	r.Flush()
	if doorRefusedIt(err) {
		return out, heldRefusal(said, err)
	}
	// An answer, or no door to give one (sudo's own failure): what was said goes on now as it was
	// said (report.Logger.Settle), a warning of the door's included, its failure the caller's.
	_ = report.Default().Settle(said, nil, nil)
	return out, err
}

// doorAsked asks the door args with stdin as its stdin, at most max bytes of its answer and
// nothing after within: an ask whose failure its caller drops (askActivity), which passes on none
// of the door's words or sudo's. The ask is one wait, said on the default logger as every wait
// is (boundedWait, what, past askQuiet), its own bound doorAskedBound's: its turn, the door's
// locks and sudo itself, all of which it covers, waited for as one. In the caller's process
// group, as doorAnswered.
func doorAsked(stdin io.Reader, max int, within time.Duration, what string, args ...string) ([]byte, error) {
	c, err := doorCommand(args...)
	if err != nil {
		return nil, err
	}
	c.SysProcAttr = &syscall.SysProcAttr{}
	c.Stdin, c.Env = stdin, withOp(os.Environ())
	return waitedFor(what, within, true, func() ([]byte, error) { return doorAnswer(c, max, runAlone(within)) })
}

// waitedFor runs ask, an ask of the door's bounded by within (doorAnswer), as one wait, said on
// the default logger as every wait is (boundedWait, what, past askQuiet): its turn, the door's
// locks and sudo itself, all of which it covers, waited for as one, dropped where its caller
// drops the ask's failure (boundedWait.dropped). The ask's end ends the wait, a failed one as
// its error: no time is said for an answer lost.
func waitedFor(what string, within time.Duration, dropped bool, ask func() ([]byte, error)) ([]byte, error) {
	var out []byte
	var err error
	done := make(chan struct{})
	go func() {
		out, err = ask()
		close(done)
	}()
	ended := func() (bool, error) {
		select {
		case <-done:
			return true, err
		default:
			return false, nil
		}
	}
	// The ask ends within its bound, so the wait ends with it; its own error is the ask's.
	_ = boundedWait{what: what, bound: doorAskedBound(within), quiet: askQuiet, done: done, dropped: dropped}.wait(context.Background(), report.Default(), ended)
	<-done
	return out, err
}

// askQuiet is how long an ask goes on before its caller says it waits (doorAsked): most end
// within milliseconds.
const askQuiet = time.Second

// doorAskedBound is the most an ask bounded by within lasts (doorAnswer): within, then sudo's
// end's grace (groupGrace) and the wait for its output (doorAnswer's WaitDelay, a second).
func doorAskedBound(within time.Duration) time.Duration { return within + groupGrace + time.Second }

// withOp is env, sudo's for the door, with this invocation's id (invocationOp: its session's,
// else its own), which sudo's rule keeps for the door (doorKept) to join its lines to the
// operation that asked: set where sudo's environment is built, never in this process's own,
// which a project command it runs would inherit.
func withOp(env []string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, remote.OpEnv+"=") })
	if op := invocationOp(); op != "" {
		out = append(out, remote.OpEnv+"="+op)
	}
	return out
}

// heldRefusal is a quiet ask's refusal err, what the door said held, as one error
// (report.Logger.Settle): the door's error line, what it held replayed as it said it
// (report.Said), or, when it proved none, the client's own error with the door's other words
// inside (doorWords), the lines it proved passed on first.
func heldRefusal(said *report.Held, err error) error {
	return report.Default().Settle(said, err, func(words string, err error) error {
		return &doorWords{words: words, err: err}
	})
}

// doorWords is a quiet ask's refusal in no error line the door proved (a door whose sudo rule
// keeps no token, or words it passed on from what it ran): a refusal still, said as the client's
// own error with those words inside it, or the exit under it with none.
type doorWords struct {
	words string
	err   error
}

func (e *doorWords) Error() string {
	if e.words == "" {
		return "the door refused: " + e.err.Error()
	}
	return "the door refused: " + e.words
}
func (e *doorWords) Unwrap() error { return e.err }

// doorAnswer runs c, a read as a project user (doorRead), for what it prints: at most max bytes,
// past which it fails, and nothing past r's bound (none when 0), its session killed then, a
// request's time that ran out a wait (runCut.wait). The read runs on files that user writes, which make it as long, and last as long, as
// that user chooses (a FIFO where a state file goes, say): every answer the deploy user waits
// on from such a read comes through here.
func doorAnswer(c *exec.Cmd, max int, r runCut) ([]byte, error) {
	out := capBuffer{max: max}
	c.Stdout = &out
	// A child of the read's that keeps its output open ends Wait a second after the read.
	c.WaitDelay = time.Second
	ownGroup(c)
	if err := c.Start(); err != nil {
		return nil, err
	}
	if err := r.wait(c); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// composeAsksHelp says whether compose's arguments (its own flags, then its verb and what
// follows) ask for compose's help: -h or --help among compose's own flags, never a flag's value
// (cli.ReadCompose). The one test of compose's help, for a project user's compose
// (dockerCompose) and devopsy's own (run): a program's -h in a container is the program's.
func composeAsksHelp(args []string) bool { return cli.ReadCompose(args).Help }

// composeEnvNamed is rest (a compose command, its verb first) with each -e or --env of exec's
// or run's that names a variable alone kept when lookup, compose's project environment
// (composeEnvironment), has its value, which values holds, and dropped when it has none, as
// compose resolves one: compose behind the door runs in the door's environment, which holds
// none of the caller's (a project command's export), and gets values in a file of variables
// (cli.DotenvLine), never on a command line. Only exec and run have the flag: another verb's
// words go on as typed.
func composeEnvNamed(rest []string, lookup func(string) (string, bool)) (out []string, values map[string]string) {
	if len(rest) == 0 || rest[0] != "exec" && rest[0] != "run" {
		return rest, nil
	}
	words := make([][]string, len(rest))
	for i, w := range rest {
		words[i] = []string{w}
	}
	for _, f := range cli.ReadCompose(rest).Flags {
		i := f.At
		flag, key, inline := strings.Cut(rest[i], "=")
		valued := flag == rest[i] && f.Next
		if flag != "-e" && flag != "--env" || !valued && !inline {
			continue
		}
		if valued {
			key = rest[i+1]
		}
		if key == "" || strings.Contains(key, "=") {
			continue
		}
		v, set := lookup(key)
		switch {
		case !set && valued:
			words[i], words[i+1] = nil, nil
		case !set:
			words[i] = nil
		default:
			if values == nil {
				values = map[string]string{}
			}
			values[key] = v
		}
	}
	return slices.Concat(words...), values
}

// ownGroup gives c a process group of its own, unless it has a session of its own already
// (doorRead's sudo): a kill of its group (killGroupAfter, claimCut) then reaches what it runs
// (the docker CLI's buildx plugin among them), and never the door's.
func ownGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
}

// killGroupAfter ends c once within has passed (never when within is 0), as stopGroup does:
// its process group when it was started in one of its own (ownGroup, a session of its own), else
// c alone (an ask of the door, sudo then ending the door); what it gives stops the clock and
// says whether it had ended c by then.
func killGroupAfter(c *exec.Cmd, within time.Duration) func() bool {
	if within <= 0 {
		return func() bool { return false }
	}
	group := c.SysProcAttr != nil && (c.SysProcAttr.Setpgid || c.SysProcAttr.Setsid)
	t := time.AfterFunc(within, func() { ending{group: group, grace: groupGrace}.end([]int{c.Process.Pid}) })
	return func() bool { return !t.Stop() }
}

// realDocker is the docker on PATH that is not this binary.
func realDocker() string {
	self := selfPath()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		candidate := filepath.Join(dir, "docker")
		r, err := filepath.EvalSymlinks(candidate)
		if err != nil || r == self {
			continue
		}
		if fi, err := os.Stat(r); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return "/usr/bin/docker"
}

// deployUser is whom a project user's door asks through sudo: the server's deploy user, by its
// record (setup.DeployUserFile) as every script takes it (deployUserNameShell), else, on a
// server with none, who owns this binary, which devopsy-server installs as the deploy user's.
// The record first, as the binary can be another's (one copied in as root), whom sudo's rules
// never name.
func deployUser() (string, error) { return deployUserOf(deployUserHost(), selfPath()) }

// deployUserOf is deployUser on h, binary the devopsy it runs: an error for a record that does
// not read (its words), never a guess.
func deployUserOf(h setupHost, binary string) (string, error) {
	if name, _, err := deployUserRecord(h); err != nil || name != "" {
		return name, err
	}
	_, uid, ok := binaryOwnerOf(binary)
	if !ok {
		return "", errors.New("this binary's owner is not known (" + binary + ")")
	}
	u := lookupLogin(h, strconv.Itoa(uid), 2)
	if u == nil {
		return "", fmt.Errorf("this binary's owner, uid %d, has no name", uid)
	}
	return u.Username, nil
}

// runDocker is `docker` for whoever finds devopsy under that name.
func runDocker(args []string) int {
	real := realDocker()
	if reachesDocker() || len(args) == 0 {
		return doorExec(real, args)
	}
	switch args[0] {
	// No daemon behind these: how devopsy learns compose's words, and a project's logout.
	case "__complete", "logout", "--version", "--help":
		return doorExec(real, args)
	case "login":
		return doorLogin(args[1:])
	case "compose":
		return dockerCompose(real, args[1:])
	}
	return doorHandOver(append([]string{"request", dockerConfig()}, args...))
}

func doorExec(path string, args []string) int {
	err := syscall.Exec(path, append([]string{"docker"}, args...), os.Environ())
	report.Fail(fmt.Errorf("running %s: %w", path, err))
	return 1
}

// doorHandOver asks the door, as the deploy user, and becomes that: sudo relays
// signals and exits with the code of what it runs.
func doorHandOver(args []string) int {
	c, err := doorCommand(args...)
	if err != nil {
		report.Fail(err)
		return 1
	}
	// The door's lines go to the session as it says them, proven with the session's token,
	// which sudo's rule keeps for it (doorKept).
	err = syscall.Exec(c.Path, append([]string{"sudo"}, c.Args[1:]...), withOp(proofEnv(os.Environ())))
	report.Fail(fmt.Errorf("running sudo: %w", err))
	return 1
}

// filledPipe is the reading end of a pipe already holding text, small enough to sit
// in it unread, with nothing left to write: a reader gone can raise no SIGPIPE, which
// devopsy takes for its session's end (interruptible).
func filledPipe(text string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if _, err := w.WriteString(text); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return r, nil
}

// dockerConfig is where this user's registry logins are.
func dockerConfig() string {
	config := os.Getenv("DOCKER_CONFIG")
	if config == "" {
		config = filepath.Join(os.Getenv("HOME"), ".docker")
	}
	return filepath.Join(config, "config.json")
}

// composeLone are compose's global flags that take no value and change only what renders,
// beside those that take one (cli.ComposeGlobalValueFlags). Any other global flag (for example --dry-run) is
// refused: the door gets the verb and what follows it, so it would run the command without.
var composeLone = []string{"--compatibility", "--all-resources"}

// composeAsk is a compose command of a project user's as the door takes it: compose's global
// flags that change what renders (global), the profiles asked (profiles: --profile's, else
// COMPOSE_PROFILES in compose's project environment), compose's project directory (dir), what follows the flags (rest, its verb first) and
// the values of the variables it names alone (values, composeEnvNamed).
type composeAsk struct {
	global, profiles []string
	dir              string
	rest             []string
	values           map[string]string
	// What the global flags give compose's loading of its environment (composeEnvironment):
	// the compose files, the files of variables and the project directory as given.
	configs, envFiles []string
	projectDir        string
}

// readComposeAsk reads compose's arguments args, environ its environment (COMPOSE_PROFILES)
// and dir its working directory, for dockerCompose and --check-start alike, compose's help
// asked before it (composeAsksHelp). A global flag the door does not take is an error: the door
// gets the verb and what follows it, so it would run the command without.
func readComposeAsk(args, environ []string, dir string) (a composeAsk, err error) {
	a.profiles, a.dir = []string{}, dir
	i := 0
loop:
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "--profile" && i+1 < len(args):
			if err := a.profile(args[i+1]); err != nil {
				return a, err
			}
			i += 2
		case slices.Contains(cli.ComposeGlobalValueFlags, arg) && i+1 < len(args):
			a.globalValue(arg, args[i+1])
			a.global = append(a.global, arg, args[i+1])
			i += 2
		case strings.HasPrefix(arg, "-"):
			name, value, valued := strings.Cut(arg, "=")
			switch {
			case valued && name == "--profile":
				if err := a.profile(value); err != nil {
					return a, err
				}
			case valued && slices.Contains(cli.ComposeGlobalValueFlags, name):
				a.globalValue(name, value)
				a.global = append(a.global, arg)
			case !valued && slices.Contains(composeLone, arg):
				a.global = append(a.global, arg)
			default:
				return a, errors.New("docker compose " + arg + ": not taken for a project user, whose door runs the command without it")
			}
			i++
		default:
			break loop
		}
	}
	// Compose's project environment, loaded once when a profile or a variable needs it.
	var env map[string]string
	var envErr error
	load := func() {
		if env == nil {
			if env, envErr = a.composeEnvironment(environ); envErr != nil {
				env = map[string]string{}
			}
		}
	}
	a.rest, a.values = composeEnvNamed(args[i:], func(key string) (string, bool) {
		load()
		v, ok := env[key]
		return v, ok
	})
	if envErr != nil {
		return a, fmt.Errorf("the variables of docker compose: %w", envErr)
	}
	// --profile replaces COMPOSE_PROFILES, as compose's WithDefaultProfiles does. With an
	// environment that does not load (a .env that does not read or parse, a missing --env-file),
	// compose's own environment's alone: what renders then fails in compose's own words.
	if len(a.profiles) == 0 {
		load()
		p, ok := env["COMPOSE_PROFILES"]
		if !ok {
			p = envValueOf(environ, "COMPOSE_PROFILES")
		}
		for _, name := range strings.Split(p, ",") {
			if name = strings.TrimSpace(name); name != "" {
				a.profiles = append(a.profiles, name)
			}
		}
	}
	return a, nil
}

// profile takes a --profile's value, one name to compose, its commas included, which the door's
// list of profiles (comma-separated, profileArgs) cannot carry as one.
func (a *composeAsk) profile(name string) error {
	if strings.Contains(name, ",") {
		return errors.New("docker compose --profile " + name + ": a profile whose name holds a comma is not taken for a project user, whose door takes the profiles as one list split at commas")
	}
	a.profiles = append(a.profiles, name)
	return nil
}

// globalValue takes what a global flag of compose's with its value says of where compose
// runs and what it loads.
func (a *composeAsk) globalValue(name, value string) {
	switch name {
	case "--project-directory":
		a.dir, a.projectDir = value, value
	case "-f", "--file":
		a.configs = append(a.configs, value)
	case "--env-file":
		a.envFiles = append(a.envFiles, value)
	}
}

// composeEnvironment is the environment compose resolves a variable in for a's global flags and
// environ, its own environment: environ (PWD from where it runs when environ has none), then its
// files of variables (--env-file, else COMPOSE_ENV_FILES, else the .env of its project
// directory, read again once its compose file is found, by COMPOSE_FILE or in a parent
// directory), by compose's own library in the order compose 5.5 loads them (toProjectOptions).
// The library's own lines go nowhere: compose says them again when it renders.
func (a composeAsk) composeEnvironment(environ []string) (map[string]string, error) {
	files := a.envFiles
	if v, ok := envLookup(environ, "COMPOSE_ENV_FILES"); ok && len(files) == 0 {
		files = strings.FieldsFunc(v, func(r rune) bool { return r == ',' })
	}
	if _, ok := envLookup(environ, "PWD"); !ok {
		if wd, err := os.Getwd(); err == nil {
			environ = append(slices.Clip(environ), "PWD="+wd)
		}
	}
	logrus.SetOutput(io.Discard)
	o, err := composecli.NewProjectOptions(a.configs, composecli.WithWorkingDirectory(a.projectDir), composecli.WithEnv(environ),
		composecli.WithEnvFiles(files...), composecli.WithDotEnv, composecli.WithConfigFileEnv, composecli.WithDefaultConfigPath,
		composecli.WithEnvFiles(files...), composecli.WithDotEnv)
	if err != nil {
		return nil, err
	}
	return o.Environment, nil
}

// envValueOf is key's value in environ, "" when unset.
func envValueOf(environ []string, key string) string {
	v, _ := envLookup(environ, key)
	return v
}

// envLookup is key's value in environ, its last, and whether it is set.
func envLookup(environ []string, key string) (string, bool) {
	for _, kv := range slices.Backward(environ) {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// render renders what a's compose is about with this user's rights, every profile's services
// in it, through real under environ, into a file of this user's for the door to take: its path.
func (a composeAsk) render(real string, environ []string) (string, error) {
	sweepRenders(os.TempDir(), time.Now())
	f, err := os.CreateTemp("", "devopsy-door-*")
	if err != nil {
		return "", err
	}
	defer f.Close()
	c := exec.Command(real, append(append([]string{"compose"}, a.global...), "--profile", "*", "config", "--format", "json")...)
	var out bytes.Buffer
	c.Stdout, c.Stderr, c.Env = &out, os.Stderr, environ
	if err := c.Run(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	data := out.Bytes()
	if len(a.values) > 0 {
		var err error
		if data, err = withEnvValues(data, a.values); err != nil {
			os.Remove(f.Name())
			return "", err
		}
	}
	if _, err := f.Write(data); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// withEnvValues is a rendered file with values under door.EnvValuesKey, which the door takes
// out before it reads the file: the file is this user's alone to read, and the door unlinks it.
func withEnvValues(rendered []byte, values map[string]string) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(rendered))
	// A large number stays as written, as the door reads it.
	d.UseNumber()
	file := map[string]any{}
	if err := d.Decode(&file); err != nil {
		return nil, fmt.Errorf("the rendered file is no JSON: %w", err)
	}
	file[door.EnvValuesKey] = values
	return json.Marshal(file)
}

// door is the door's leading arguments for a's file f: compose's, or a judge's.
func (a composeAsk) door(request, f string) []string {
	return []string{request, dockerConfig(), f, strings.Join(a.profiles, ","), a.dir}
}

// dockerCompose renders what a compose command is about, with this user's rights,
// and asks the door to run the verb on that.
func dockerCompose(real string, args []string) int {
	dir, _ := os.Getwd()
	// No daemon behind compose's own help.
	if composeAsksHelp(args) {
		return doorExec(real, append([]string{"compose"}, args...))
	}
	a, err := readComposeAsk(args, os.Environ(), dir)
	if err != nil {
		report.Fail(err)
		return 1
	}
	// No daemon behind compose's version.
	if len(a.rest) > 0 && a.rest[0] == "version" {
		return doorExec(real, append([]string{"compose"}, args...))
	}
	// A whole project by its name (composeDownProject): no file to render.
	if len(a.rest) > 0 && a.rest[0] == "down" && !slices.Contains(a.global, "-f") {
		if i := slices.Index(a.global, "-p"); i >= 0 {
			return doorHandOver(append([]string{"down", a.global[i+1]}, a.rest[1:]...))
		}
	}
	if len(a.rest) > 0 && a.rest[0] == "config" {
		// What a release is about to bind: steps write in an entry before anything
		// starts, and only the door may make one. What Docker would make at `up`, sooner.
		if f, err := a.render(real, os.Environ()); err == nil {
			// A refusal goes on to compose's own config.
			_, err := doorAnswered(false, maxPath, doorAskWait, "entries", f)
			sayDoorRefusal(report.WarnLevel, err)
			os.Remove(f)
		}
		return doorExec(real, append([]string{"compose"}, args...))
	}
	f, err := a.render(real, os.Environ())
	if err != nil {
		report.Fail(fmt.Errorf("the compose file does not render: %w", err))
		return 1
	}
	code := doorHandOver(append(a.door("compose", f), a.rest...))
	// Here only when sudo did not run: the door takes the file once it does.
	os.Remove(f)
	return code
}

// sweepRenders removes this user's renders in dir an hour old: one a sudo that ran and
// refused left (the door takes the file once it answers, and nothing of the client's runs
// after sudo). Each holds the project's variables, its owner's alone to read.
func sweepRenders(dir string, now time.Time) {
	old, _ := filepath.Glob(filepath.Join(dir, "devopsy-door-*"))
	for _, f := range old {
		fi, err := os.Lstat(f)
		if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) < time.Hour {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Getuid() {
			os.Remove(f)
		}
	}
}

// runMntReady gets an environment's shared/mnt ready, whichever user this is: a
// plain directory, as ever, for who reaches Docker, or where the door gives no answer,
// whose binds it then refuses. For a project user a link into the deploy user's space,
// where it writes inside an entry and never replaces one.
func runMntReady(args []string) int {
	if len(args) != 1 {
		return usage(nil, cli.WordsError(remote.MntReadyFlag, args, "<environment directory>"))
	}
	mnt := filepath.Join(args[0], "shared", "mnt")
	if _, err := os.Lstat(mnt); err == nil {
		return 0
	}
	if !reachesDocker() {
		answer, err := doorAnswered(false, maxPath, doorAskWait, "mnt", args[0])
		if out := strings.TrimSpace(string(answer)); err == nil && out != "" {
			if err := os.Symlink(out, mnt); err != nil {
				report.Fail(err)
				return 1
			}
			return 0
		}
		// The door itself said no, past sudo: not a server with no door. Its words are its
		// own, a code for the admin among them.
		if sayDoorRefusal(report.ErrorLevel, err) {
			return 1
		}
	}
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		report.Fail(err)
		return 1
	}
	return 0
}

// cloneDirReady gets a clone's directory ready, whichever user this is: a plain one
// for who reaches Docker, or where the door gives no answer, which it then keeps
// reflinks off. For a project user the door's, on the data's filesystem, where a root
// container's clone is out of reach: this user would otherwise own what holds it. A door that
// refused (doorRefusedIt, whatever words it said, none included) is that refusal, never a plain
// directory.
func cloneDirReady(into string) error {
	if !reachesDocker() {
		answer, err := doorAnswered(false, maxPath, doorAskWait, "clone", into)
		if doorRefusedIt(err) {
			return err
		}
		if err == nil {
			out := strings.TrimSpace(string(answer))
			if out == "" {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(into), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(out, into); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			return nil
		}
	}
	return os.MkdirAll(into, 0o700)
}

// doorEntry asks the door to make an entry of mnt: a file, or a directory.
func doorEntry(mnt, e string, file bool) error {
	kind := "dir"
	if file {
		kind = "file"
	}
	_, err := doorAnswered(true, maxPath, doorAskWait, "entry", mnt, e, kind)
	return err
}

// exitKind is the kind an ask that answers by kind exits for (kindExits), read from err, the
// run of its sudo; ok unset for an exit that is none of them (sudo's own failure, a door
// killed), of which the door said nothing.
func exitKind(err error) (k doorKind, ok bool) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0, false
	}
	return kindOfExit(ee.ExitCode())
}

// doorSaid is a refusal of kind k the door said, as this side's outcome of it (what, said as
// info after the door's error, saidAbove), marked as doorKindOf reads that kind on the door's
// side (report.Refused, forNow, waitEnded, none for what kept it from telling): the one reading
// of an ask that answers by kind (exitKind), so a check exits by it (kindExit), a load's ask for
// the uids as the judge.
func doorSaid(what string, k doorKind) error {
	return saidAbove{msg: what, err: doorMarked(errors.New(what), k)}
}

// doorMarked is err with the mark doorKindOf reads as kind k (report.Refused, forNow, waitEnded,
// none for what kept the door from telling): a kind another process told by its code (sudo's
// exit, doorSaid; a listing's devopsy's, loadMarked) made a mark again, as its own side made it.
func doorMarked(err error, k doorKind) error {
	switch k {
	case refusedToFix:
		return report.Refused(err)
	case refusedForNow:
		return forNow{err}
	case waitRanOut:
		return waitMarked{err}
	}
	return err
}

// waitMarked is an error that is a wait that ran out (waitEnded, in errors.As) with words of its
// own (doorMarked).
type waitMarked struct{ error }

func (w waitMarked) Unwrap() error { return w.error }

func (w waitMarked) As(target any) bool {
	if p, ok := target.(*waitEnded); ok {
		*p = waitEnded(w.Error())
		return true
	}
	return false
}

// loadMarked is err, a listing's (images.ListCompose), with the mark of its devopsy's load's kind
// (images.LoadFailed, doorMarked), for a check that lists to exit by it (kindExit); err as it is
// otherwise.
func loadMarked(err error) error {
	if lf := (*images.LoadFailed)(nil); errors.As(err, &lf) {
		if k, ok := kindOfExit(lf.Code); ok {
			return doorMarked(err, k)
		}
	}
	return err
}

// doorRefusedIt says whether an ask got as far as the door, whose refusal is doorAskRefused: the
// one test of a refusal, by the door's exit, never by its words (report.SaidIn, doorWords), so one
// it said nothing of, or proved none of, is a refusal still. sudo with no rule for this user
// fails 1, which is every server with no door.
func doorRefusedIt(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == doorAskRefused
}

// sayDoorRefusal says a quiet ask's refusal err in its words at lv (report.SayErr) and says
// whether err was one: the lines the door proved passed on as it said them (report.Said), so a
// code's first line stays the first and a detail keeps its one prefix, and any words it did not
// prove (doorWords) as this devopsy's own, those words inside it. lv is the caller's: an error
// where it fails with the refusal, a warning where it goes on past it, the door's error line then
// said as a warning (report.Logger.GoesOn's rule).
func sayDoorRefusal(lv report.Level, err error) bool {
	if !doorRefusedIt(err) {
		return false
	}
	report.SayErr(lv, err)
	return true
}
