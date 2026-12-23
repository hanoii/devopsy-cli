package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/vocab"
	"github.com/klauspost/compress/zstd"
)

// End-to-end: build the binary and run it against a fake docker that prints
// what it received.

var binary string

// sshdBinary is the sync fakes' sshd (internal/testsshd), built beside binary.
var sshdBinary string

// sshdEnv is testsshd's mode, then the signals its sshd script came with ignored.
const sshdEnv = "DEVOPSY_TEST_SSHD"

// startWait bounds a test's wait for what it then acts on (a hook
// started, a lock waited for): it only decides how soon a test that
// never gets there fails, so it is long, for a loaded machine (the
// tests run in parallel, and macOS takes seconds then for the first
// exec of each fake script). What a test checks keeps its own bound.
const startWait = time.Minute

func TestMain(m *testing.M) {
	// A door build's stopper, the test binary as devopsy (selfPath).
	if len(os.Args) > 1 && os.Args[1] == builderIdleFlag {
		os.Exit(runBuilderIdle(os.Args[2:]))
	}
	if dir := os.Getenv("DEVOPSY_TEST_GC_ON_BUILDER"); dir != "" {
		gcOnBuilderHelper(dir) // TestGCCutMidBootLeavesTheBuilderStopped
	}
	if spec := os.Getenv("DEVOPSY_TEST_LOCKED_DOCKER"); spec != "" {
		lockedDockerHelper(spec) // TestComposeRunHoldsStartLocks
	}
	// The sync fakes' unzstd: a zstd file decompressed to stdout, any other as it is (a fake's
	// take is a plain tar, an import's copy zstd, copyTar).
	if os.Getenv("DEVOPSY_TEST_UNZSTD") != "" && len(os.Args) == 2 {
		os.Exit(unzstdHelper(os.Args[1]))
	}
	if dir := os.Getenv("DEVOPSY_TEST_RECORD_RUN"); dir != "" {
		recordRunHelper(dir) // TestARunUnrecordedLeavesNoFile
	}
	if os.Getenv("DEVOPSY_TEST_OPEN_FILES") != "" {
		openFilesHelper() // TestDoorRaisesItsOpenFiles, TestDoorRunsWithNoCPULimit
	}
	if dir := os.Getenv("DEVOPSY_TEST_DOOR_COMPOSE"); dir != "" {
		doorComposeHelper(dir) // TestDoorComposeHandsThePinnedFile
	}
	if args := os.Getenv("DEVOPSY_TEST_DOOR_LOGIN"); args != "" {
		os.Exit(doorLogin(strings.Fields(args))) // TestDoorLoginIsSavedUnchecked
	}
	// The end flag as a keys script runs it, the user's processes ended by a fake that says so
	// in DEVOPSY_TEST_ENDED (TestRemovalCuts).
	if ended := os.Getenv("DEVOPSY_TEST_ENDED"); ended != "" && len(os.Args) == 3 && os.Args[1] == remote.EndProjectUserFlag {
		os.Exit(endProjectUserWith(os.Args[2:], func(who string) error {
			f, err := os.OpenFile(ended, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.WriteString(who + "\n")
			return err
		}))
	}
	// A claim's guard ended with a signal already waiting (TestDoorClaimEndKeepsALateSignal).
	if space := os.Getenv("DEVOPSY_TEST_CLAIM_END"); space != "" {
		s := &doorSide{policy: door.Policy{Project: "shop", Space: space}}
		g := &claimCut{s: s, ch: make(chan os.Signal, 1), done: make(chan struct{})}
		if _, err := g.workDir(); err != nil {
			panic(err)
		}
		g.ch <- syscall.SIGTERM
		g.end()
		os.Exit(0)
	}
	// An upgrade's apply exec'd by a devopsy holding the session's token (TestApplyAfterUpgradeProves).
	if exe := os.Getenv("DEVOPSY_TEST_APPLY"); exe != "" {
		proveWith(proofToken)
		os.Exit(applyAfterUpgrade(report.Default(), exe, []string{remote.ServerSetupFlag, "apply"}, ""))
	}
	if vet := os.Getenv("DEVOPSY_TEST_VET_CUT"); vet != "" {
		vetCutHelper(vet) // TestDoorVetCutBySignal
	}
	if os.Getenv("DEVOPSY_TEST_EXEC_DECIDED") != "" {
		// TestDoorGivesWhatItExecsItsStops: as runDoor, then the exec.
		holdStops()
		panic(execDecided("/bin/sh", []string{"sh", "-c", "grep '^SigIgn:' /proc/self/status"}, os.Environ()))
	}
	dir := filepath.Dir(unhandledPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	// A run before with this pid left its refusals: this run's alone count.
	if err := os.Remove(unhandledPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		panic(err)
	}
	binary = filepath.Join(dir, "devopsy")
	// Static, as a release builds it (.goreleaser.yaml): a project user's login shell is it.
	// With the proof's leak check on (remote.proofLeaks): a session's frame or announcement
	// shown unread, or a line of devopsy's unproven, is recorded beside the refused calls, and
	// fails the run the same way. Marked a checkout's build, as scripts/devopsy's: a test's
	// --upgrade never downloads a release.
	repo, err := filepath.Abs("../..")
	if err != nil {
		panic(err)
	}
	build := exec.Command("go", "build", "-ldflags", "-X github.com/hanoii/devopsy-cli/internal/remote.proofLeaks="+unhandledPath+" -X main.checkout="+repo, "-o", binary, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		panic(string(out))
	}
	sshdBinary = filepath.Join(dir, "testsshd")
	if out, err := exec.Command("go", "build", "-o", sshdBinary, "../../internal/testsshd").CombinedOutput(); err != nil {
		panic(string(out))
	}
	// Every test shares the process's environment: one that changes it (code that clears or
	// sets it, run in process) changes what every parallel test after it sees, t.TempDir's
	// TMPDIR included, so the run fails, whatever passed.
	environ := os.Environ()
	code := m.Run()
	if now := os.Environ(); !slices.Equal(now, environ) {
		fmt.Fprintf(os.Stderr, "the tests left the environment changed:\nbefore: %q\nafter: %q\n", environ, now)
		code = 1
	}
	// A fake's wait whose bound came first: a hold its test never let go, which costs every run
	// that bound (Checks).
	if reached, err := testfile.BoundsReached(); err != nil || reached != "" {
		fmt.Fprintf(os.Stderr, "fakes' waits reached their bound, their holds never let go by their tests (%v):\n%s", err, reached)
		code = 1
	}
	// A call a fake docker refused fails a test only through devopsy's exit or words, which
	// may take the refusal for an answer: every one recorded fails the run, and so does a fake
	// that saw the session's proof (proofKept), a frame the operator showed unread and a line
	// of devopsy's it showed unproven.
	if calls, err := os.ReadFile(unhandledPath); err == nil && len(calls) > 0 {
		fmt.Fprintf(os.Stderr, "a fake docker refused calls it does not know (name them in the fake), a fake saw the session's proof, or a session's frame, announcement or line of devopsy's passed its reader unproven:\n%s", calls)
		code = 1
	}
	for _, once := range []func() (string, error){fakeBinOnce, syncBinOnce} {
		if bin, err := once(); err == nil {
			_ = os.Chmod(bin, 0o755) // read-only, so RemoveAll could not empty it
		}
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

// unhandledPath is where the fake dockers record each call they do not know (exit 64), beside
// the test binary, which TestMain makes there; unhandledCalls is it as a shell word.
var (
	unhandledPath  = filepath.Join(os.TempDir(), fmt.Sprintf("devopsy-test-%d", os.Getpid()), "fake-docker-unhandled")
	unhandledCalls = "'" + unhandledPath + "'"
)

// proofKept is a fake's first lines (the fake dockers', the shared project commands'): a process
// that sees the session's token (remote.ProofEnv, or the head's own remote.ProofVar exported)
// records itself as a call nobody fakes, which fails the run, and fails: compose passes a
// variable a compose file names into a container.
var proofKept = `[ -z "${` + remote.ProofEnv + `+x}${` + remote.ProofVar + `+x}" ] || { echo "the session's proof reached $0: $*" >&2; echo "the session's proof reached $0: $*" >>` + unhandledCalls + `; exit 64; }
`

// dockerKept is a fake docker's first lines: proofKept, and the same for the descriptor a
// project's file gets (report.ProofFDEnv), which devopsy never hands Docker: neither its variable
// nor, where a test names its number (FAKE_PROOF_FD), the token at it (/dev/fd opens the file
// anew on Linux only).
var dockerKept = proofKept + `if [ -n "${` + report.ProofFDEnv + `+x}" ] || { [ -n "${FAKE_PROOF_FD:-}" ] && grep -qxE '[0-9a-f]{32}' "/dev/fd/$FAKE_PROOF_FD" 2>/dev/null; }; then echo "the session's proof's descriptor reached $0: $*" >&2; echo "the session's proof's descriptor reached $0: $*" >>` + unhandledCalls + `; exit 64; fi
`

// fakeBin is a directory with a fake docker and this devopsy, written
// once (fakeBinOnce), since macOS takes seconds, under the parallel
// tests, for the first exec of each new script. Every test shares it, so
// it is read-only: a test that writes there fails at once.
func fakeBin(t *testing.T) string {
	t.Helper()
	bin, err := fakeBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// fakeRequired answers compose's config -q and config --variables as compose does for the
// -f files' ${VAR:?msg} and ${VAR?msg}: -q fails on the first one unset (or empty, for :?)
// with compose's words, --variables lists each as required.
// killParent is a fake's shell function, beside testfile.Waits, that kills
// the process that ran it outright (SIGKILL, as the OOM killer does) and
// waits, bounded, until it is gone: a kill is only sent, so a fake that
// exits at once can be seen exiting by the parent it was to kill, which
// then goes on and says so (seen under a loaded suite). Gone is reaped: a
// parent's parent that reaps late (one that waits for its output's end
// first, which the fake still holds) costs the whole bound, which fails the
// run.
const killParent = `killParent() {
  kill -KILL "$PPID" 2>/dev/null
  waitPidGone "$PPID" 10 "$0: the parent it killed, $PPID"
}
`

const fakeRequired = `case "$*" in *' config -q'|*' config --variables --format json')
  files= next=
  for a in "$@"; do [ -z "$next" ] || files="$files $a"; next=; [ "$a" != -f ] || next=1; done
  req=$(cat $files 2>/dev/null | grep -o '[$][{][A-Za-z_][A-Za-z0-9_]*:*[?][^}]*[}]' | sort -u)
  case "$*" in *' config -q')
    printf '%s\n' "$req" | while IFS= read -r r; do
      [ -n "$r" ] || continue
      n=${r#??}; n=${n%%[:?]*}; m=${r#*[?]}; m=${m%?}
      eval "set=\${$n+x} v=\${$n:-}"
      case $r in *:[?]*) [ -n "$v" ] && continue ;; *) [ -n "$set" ] && continue ;; esac
      echo "required variable $n is missing a value${m:+: $m}" >&2; exit 1
    done; exit ;;
  esac
  printf '{'; sep=
  for r in $(printf '%s\n' "$req" | sed 's/^..\([A-Za-z0-9_]*\).*/\1/' | sort -u); do printf '%s"%s":{"Required":true}' "$sep" "$r"; sep=,; done
  echo '}'; exit 0 ;;
esac
`

var fakeBinOnce = sync.OnceValues(func() (string, error) {
	bin, err := os.MkdirTemp(filepath.Dir(binary), "bin")
	if err != nil {
		return "", err
	}
	docker := "#!/bin/sh\n" + dockerKept + "[ -z \"${DOCKER_LOG:-}\" ] || echo \"$*\" >>\"$DOCKER_LOG\"\n" + fakeRequired + "case \"$*\" in *' ps --help') echo 'Usage:  docker compose ps [OPTIONS] [SERVICE...]'; exit 0 ;; *' config --format json') echo '{\"services\":{\"x\":{\"image\":\"x\"}}}'; exit 0 ;; 'image inspect --format '*|'image inspect -f '*) echo 'No such image' >&2; exit 1 ;;\n  *' ps -a --format {{.Name}} '*) [ -z \"${FAKE_PS:-}\" ] || { printf \"$FAKE_PS\"; exit 0; } ;;\n  version) [ -z \"${FAKE_DOCKER_DOWN:-}\" ] || exit 1; exit 0 ;;\n  # The floor (dockerFloors), as a release's --server-ready reads it.\n  'info --format {{json .}}') echo '{\"DriverStatus\":[[\"driver-type\",\"io.containerd.snapshotter.v1\"]]}'; exit 0 ;;\n  'compose version --short') echo 5.5.0; exit 0 ;;\n  # compose's commands, as its completion lists them (cli.ComposeCommands).\n  '__complete compose ') for c in attach build commit config cp create down events exec export images kill logs ls pause port ps publish pull push restart rm run scale start stats stop top unpause up version volumes wait watch; do printf '%s\\tx\\n' \"$c\"; done; echo :4; exit 0 ;;\n  'buildx version') echo 'github.com/docker/buildx v0.38.2 e25e2b7a4b6a'; exit 0 ;;\n  'inspect -f '*) [ -z \"${FAKE_HEALTH:-}\" ] || echo \"$FAKE_HEALTH $4\"; exit 0 ;;\n  # What devopsy asks that answers nothing here: no container, image, volume or network listed, a\n  # removal, a pull, a build or a run done.\n  'volume ls '*|'network ls '*|'image ls '*|'version --format '*|'ps -q '*|'ps -aq '*|'ps -a --no-trunc '*|'ps -a --filter '*|'rm -f '*|'pull -q '*|'inspect '*|'image prune -f'|'build -q -t '*) exit 0 ;;\n  # devopsy's own containers, compose's commands and a docker command handed on print their\n  # arguments below, which the tests read.\n  'run --rm --name devopsy-'*|'compose '*|'ps -a') ;;\n  # Anything else is a call nobody faked, or a mistyped one: it fails the test.\n  *) echo \"fake docker: unhandled: $*\" >&2; echo \"$*\" >>" + unhandledCalls + "; exit 64 ;;\nesac\nfor a in \"$@\"; do printf '[%s]' \"$a\"; done\necho\necho \"project=${COMPOSE_PROJECT_NAME:-unset} foo=${FOO:-unset}\"\n"
	if err := testfile.Write(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		return "", err
	}
	// The custom commands below call devopsy recursively.
	if err := os.Symlink(binary, filepath.Join(bin, "devopsy")); err != nil {
		return "", err
	}
	return bin, readOnly(bin)
})

// readOnly makes a directory of fakes that tests share, and its files,
// read-only.
func readOnly(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			if err := os.Chmod(filepath.Join(dir, e.Name()), 0o555); err != nil {
				return err
			}
		}
	}
	return os.Chmod(dir, 0o555)
}

// releaseFile is name beside the code/ that current points at.
func releaseFile(t *testing.T, current, name string) string {
	t.Helper()
	code, err := filepath.EvalSymlinks(current)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(filepath.Dir(code), name)
}

func runDevopsy(t *testing.T, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string{"PATH=" + fakeBin(t) + ":/usr/bin:/bin", "DEVOPSY_HOME=" + t.TempDir(), "HOME=" + t.TempDir()}, testfile.GitConfigOff...), env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if !forges(env) && !frames(env) && remote.LeaksProof(out) {
		t.Errorf("devopsy printed a frame's end or a token announced:\n%q", out)
	}
	return string(out), code
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEnd(t *testing.T) {
	t.Parallel()
	// Resolved, as the binary sees its working directory (macOS /var symlink).
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "My Proj")
	dot := filepath.Join(root, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	write(t, filepath.Join(dot, ".env"), "FOO=from_env\n", 0o644)
	// Calls compose's `top` through devopsy, which the guard allows.
	write(t, filepath.Join(dot, "commands", "top"),
		"#!/bin/sh\necho \"cmd=$DEVOPSY_COMMAND_NAME args=$#:$*\"\ndevopsy top\n", 0o755)
	// No shebang: run with sh.
	write(t, filepath.Join(dot, "commands", "bare"), "echo bare ran\n", 0o755)
	sub := filepath.Join(root, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	out, code := runDevopsy(t, sub, nil, "config", "--services", "x y")
	if code != 0 || !strings.Contains(out, "[compose][-f]["+dot+"/compose.yaml][config][--services][x y]") ||
		!strings.Contains(out, "project=myproj foo=from_env") {
		t.Fatalf("passthrough (%d):\n%s", code, out)
	}

	out, code = runDevopsy(t, sub, []string{"FOO=caller"}, "top", "a b", "c")
	if code != 0 || !strings.Contains(out, "cmd=top args=2:a b c") ||
		!strings.Contains(out, "[top]") || !strings.Contains(out, "foo=caller") {
		t.Fatalf("custom command (%d):\n%s", code, out)
	}

	out, code = runDevopsy(t, sub, nil, "bare")
	if code != 0 || !strings.Contains(out, "bare ran") {
		t.Fatalf("no-shebang command (%d):\n%s", code, out)
	}

	out, code = runDevopsy(t, t.TempDir(), nil, "ps")
	if code != 1 || !strings.Contains(out, ".devopsy/ not found") {
		t.Fatalf("outside a project (%d):\n%s", code, out)
	}

	out, code = runDevopsy(t, t.TempDir(), nil, "--version")
	if code != 0 || !strings.Contains(out, "devopsy dev") || !strings.Contains(out, "\ndocker compose 5.5.0\ndocker buildx 0.38.2\n") {
		t.Fatalf("--version outside a project (%d):\n%s", code, out)
	}
	// The first line is the version alone, which serverRelease and install.sh read.
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "devopsy dev") || !strings.HasPrefix(lines[1], "| --match-server-version: ") ||
		!strings.HasSuffix(lines[1], " "+matchFloor) {
		t.Fatalf("--version's first lines:\n%s", out)
	}
	out, code = runDevopsy(t, t.TempDir(), nil, "--version", "--json")
	var said map[string]string
	if err := json.Unmarshal([]byte(out), &said); code != 0 || err != nil {
		t.Fatalf("--version --json (%d, %v):\n%s", code, err, out)
	}
	// The fake docker answers no "docker version": a tool not available has no key.
	if want := map[string]string{"devopsy": strings.TrimPrefix(lines[0], "devopsy "), "match_server_version_oldest": matchFloor,
		"compose": "5.5.0", "buildx": "0.38.2"}; !maps.Equal(said, want) {
		t.Fatalf("--version --json: %v, want %v", said, want)
	}

	// The word goes to compose, devopsy prints nothing of its own.
	out, code = runDevopsy(t, sub, nil, "version")
	if code != 0 || strings.Contains(out, "devopsy dev") || !strings.Contains(out, "[version]") {
		t.Fatalf("version word (%d):\n%s", code, out)
	}

	// -v: what devopsy decided, before the notice; nested devopsy calls
	// (the top command calls devopsy top) are verbose too.
	for _, flag := range []string{"-v", "-vv"} {
		out, code = runDevopsy(t, sub, nil, flag, "top")
		if code != 0 || strings.Count(out, "devopsy: debug: project "+dot) != 2 ||
			!strings.Contains(out, "devopsy: debug: running '"+dot+"/commands/top'") {
			t.Fatalf("%s (%d):\n%s", flag, code, out)
		}
	}
	out, code = runDevopsy(t, sub, []string{"DEVOPSY_VERBOSE=true"}, "ps")
	if code != 0 || !strings.Contains(out, "devopsy: debug: loaded "+dot+"/.env") {
		t.Fatalf("DEVOPSY_VERBOSE (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, sub, nil, "ps")
	if code != 0 || strings.Contains(out, "devopsy: project") {
		t.Fatalf("not verbose by default (%d):\n%s", code, out)
	}

	// Bare devopsy: help, anywhere, exit 0.
	out, code = runDevopsy(t, sub, nil)
	if code != 0 || !strings.Contains(out, "Project commands (") || !strings.Contains(out, "top") {
		t.Fatalf("bare devopsy in a project (%d):\n%s", code, out)
	}
	// Compose's help for a command, as devopsy's.
	if out, code := runDevopsy(t, sub, nil, "ps", "--help"); code != 0 || !strings.Contains(out, "Usage:  devopsy ps [OPTIONS] [SERVICE...]") || strings.Contains(out, "docker compose") || strings.Contains(out, "Running ") {
		t.Errorf("compose help (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), nil)
	if code != 0 || !strings.Contains(out, "Not in a devopsy project") {
		t.Fatalf("bare devopsy outside (%d):\n%s", code, out)
	}
}

// A -h or --help of the program in a container (past exec's or run's service, --shell's --)
// is the program's, never compose's own help (composeAsksHelp): devopsy execs the command,
// rather than run it with its output captured and "docker compose" in it rewritten.
func TestProgramsHelpWordIsNotComposes(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tmp, ".devopsy", "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	// The fake docker prints its arguments: the program's own are printed as typed only
	// when devopsy execs it.
	for _, args := range [][]string{
		{"exec", "a", "grep", "-h", "docker compose", "notes"},
		{"--shell", "a", "--", "grep", "-h", "docker compose", "notes"},
		{"run", "--rm", "a", "echo", "docker compose", "--help"},
	} {
		out, code := runDevopsy(t, tmp, nil, args...)
		if code != 0 || !strings.Contains(out, "[docker compose]") {
			t.Errorf("%v (%d): the program's words were rewritten, so its output was captured:\n%s", args, code, out)
		}
	}
}

// `@target <subcommand> --help` explains and never touches the server, even
// for a target that does not exist.
func TestRemoteSubcommandHelp(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dot := filepath.Join(tmp, "app", ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	for _, sub := range []string{"--release", "--rollback", "--releases", "--shell", "--shell-host", "--env", "--debug"} {
		out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "@prod", sub, "--help")
		if code != 0 || !strings.Contains(out, "@<target> "+sub) {
			t.Errorf("%s --help (%d):\n%s", sub, code, out)
		}
	}
	// Without a target, outside any project, each flag's help is the
	// same: help needs neither (--debug's own is about this machine).
	outside := t.TempDir()
	for flag, help := range cli.RemoteCommandHelp {
		if flag == "--debug" {
			help = cli.DebugHelp
		}
		for _, word := range []string{"--help", "-h"} {
			if out, code := runDevopsy(t, outside, nil, flag, word); code != 0 || out != help {
				t.Errorf("%s %s without a target (%d):\n%s", flag, word, code, out)
			}
		}
	}
	// After the flag's later words too, all devopsy's own (cli.HelpAsked), up to a --; never
	// after those a flag hands on (--shell's command, --ssh-option's command line).
	passes := map[string]bool{}
	for _, g := range cli.Flags {
		for _, f := range g.Flags {
			passes[f.Name] = passes[f.Name] || f.Passes
		}
	}
	for flag, help := range cli.RemoteCommandHelp {
		if flag == "--debug" {
			help = cli.DebugHelp
		}
		args := []string{flag, "x", "--help"}
		if passes[flag] {
			if out, _ := runDevopsy(t, outside, nil, args...); out == help {
				t.Errorf("%s x --help printed devopsy's help:\n%s", flag, out)
			}
			continue
		}
		if out, code := runDevopsy(t, outside, nil, args...); code != 0 || out != help {
			t.Errorf("%s x --help without a target (%d):\n%s", flag, code, out)
		}
		if out, _ := runDevopsy(t, outside, nil, flag, "--", "--help"); out == help {
			t.Errorf("%s -- --help printed devopsy's help:\n%s", flag, out)
		}
	}
	for _, args := range [][]string{
		{"@prod", "--vars", "set", "A", "--help"},
		{"@prod", "--releases", "remove", "1", "-h"},
		{"@prod", "--snapshots", "restore", "1", "--yes", "--help"},
		{"@prod", "--status", "--json", "--help"},
		{"@vm1:", "--ssh-keys", "--for", "shop", "add", "key.pub", "--help"},
		{"@vm1:", "--server-setup", "--yes", "--help"},
		{"@vm1:", "--server-info", "--json", "--help"},
	} {
		out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, args...)
		if code != 0 || out != cli.RemoteCommandHelp[args[1]] {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
	}
	if out, _ := runDevopsy(t, filepath.Join(tmp, "app"), []string{"DEVOPSY_SERVER=nowhere.invalid", "DEVOPSY_SSH_COMMAND=false"}, "@prod", "--shell", "app", "--help"); out == cli.RemoteCommandHelp["--shell"] {
		t.Errorf("@prod --shell app --help printed devopsy's help:\n%s", out)
	}
	if out, code := runDevopsy(t, outside, nil, "--init", "--help"); code != 0 || !strings.HasPrefix(out, "Usage: devopsy --init [<project>]\n") || fileExists(filepath.Join(outside, ".devopsy")) {
		t.Errorf("--init --help (%d):\n%s", code, out)
	}
	// Server commands, on a server named alone or not resolvable at all.
	for _, addr := range []string{"vm1", "vm1:", "pr-1"} {
		for _, sub := range []string{"--ssh-keys", "--ssh-config", "--environments", "--upgrade", "--match-server-version"} {
			out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "@"+addr, sub, "--help")
			if code != 0 || !strings.Contains(out, "Usage: devopsy @<server> "+sub) {
				t.Errorf("@%s %s --help (%d):\n%s", addr, sub, code, out)
			}
		}
	}
	// --project-users's words each print its help, the setup's included, which completion
	// offers --help to.
	for _, words := range [][]string{{"list", "--help"}, {"add", "--help"}, {"remove", "-h"}, {"setup", "--help"}, {"setup", "/srv/door", "--yes", "-h"}} {
		out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, append([]string{"@vm1:", "--project-users"}, words...)...)
		if code != 0 || !strings.HasPrefix(out, "Usage: devopsy @<server> --project-users ") {
			t.Errorf("--project-users %s (%d):\n%s", strings.Join(words, " "), code, out)
		}
	}
	// An environment's command needs an environment.
	if out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "@vm1:", "--releases"); code == 0 || !strings.Contains(out, "--releases needs an environment\ndevopsy: | to fix it:\ndevopsy: | name one of the server's after the colon (@vm1:prod, say)\ndevopsy: | the server's environments, under projects:\ndevopsy: | $ devopsy @vm1: --server-info\n") {
		t.Errorf("@vm1: --releases (%d):\n%s", code, out)
	}
	// A lone flag devopsy does not know is a typo, whatever the address
	// (compose's flags never stand alone); with anything after it, it is
	// compose's.
	for _, addr := range []string{"@vm1:", "@prod", "@vm1:prod"} {
		if out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, addr, "--ssh-host"); code == 0 || !strings.Contains(out, "--ssh-host is not a devopsy flag (did you mean --shell-host?)") || strings.Contains(out, "needs an environment") {
			t.Errorf("%s --ssh-host (%d):\n%s", addr, code, out)
		}
	}
	if out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "@vm1:", "--frobnicate"); code == 0 || !strings.Contains(out, "--frobnicate is not a devopsy flag\ndevopsy: | devopsy's flags:\ndevopsy: | $ devopsy --help\n") {
		t.Errorf("@vm1: --frobnicate (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "--ssh-host"); code == 0 || !strings.Contains(out, "--ssh-host is not a devopsy flag (did you mean --shell-host?)") {
		t.Errorf("local --ssh-host (%d):\n%s", code, out)
	}
	out, code := runDevopsy(t, filepath.Join(tmp, "app"), nil, "@prod", "--help")
	if code != 0 || !strings.Contains(out, "<flag> --help") {
		t.Errorf("@prod --help (%d):\n%s", code, out)
	}
	// --debug's local topics are refused before SSH.
	env := []string{"DEVOPSY_SERVER=nowhere.invalid", "DEVOPSY_SSH_COMMAND=false"}
	for _, topic := range []string{"environments", "schema"} {
		out, code := runDevopsy(t, filepath.Join(tmp, "app"), env, "@prod", "--debug", topic)
		if code == 0 || !strings.Contains(out, "without a target") {
			t.Errorf("--debug %s (%d):\n%s", topic, code, out)
		}
	}
}

// Aliases refuse release and rollback before touching SSH, except from
// their source, and work outside a project.
func TestUserTargets(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  vm1-traefik: {project: traefik, to: \"nowhere.invalid:main\"}\n", 0o644)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tmp, "app", ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	env := []string{"DEVOPSY_HOME=" + home}
	for _, sub := range []string{"--release", "--rollback"} {
		out, code := runDevopsy(t, filepath.Join(tmp, "app"), env, "@vm1-traefik", sub)
		if code == 0 || !strings.Contains(out, "without source") {
			t.Errorf("%s (%d):\n%s", sub, code, out)
		}
	}
	// What releases nothing (--releases lists them) goes through such an
	// alias from anywhere, to the server.
	sshLog := filepath.Join(tmp, "ssh.log")
	write(t, filepath.Join(tmp, "ssh"), "#!/bin/sh\necho \"$@\" >>"+sshLog+"\nexit 255\n", 0o755)
	if out, code := runDevopsy(t, tmp, append([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(tmp, "ssh")}, env...), "@vm1-traefik", "--releases"); !fileExists(sshLog) {
		t.Errorf("--releases through an alias without source did not connect (%d):\n%s", code, out)
	}
	// With source, only from that directory ("~/" is the home directory),
	// where the guard lets it through to the usual release checks.
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  vm1-traefik: {source: ~/app, to: \"nowhere.invalid:main\"}\n", 0o644)
	write(t, filepath.Join(tmp, "app", ".devopsy", "config.yaml"), "project: traefik\nenvironments:\n  main: {}\n", 0o644)
	write(t, filepath.Join(tmp, "other", ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	withHome := append([]string{"HOME=" + tmp, "DEVOPSY_SSH_COMMAND=false"}, env...)
	out, code := runDevopsy(t, filepath.Join(tmp, "other"), withHome, "@vm1-traefik", "--release")
	if code == 0 || !strings.Contains(out, "releases only from its source, ~/app") || !strings.Contains(out, filepath.Join(tmp, "other")) {
		t.Errorf("release from another project (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), withHome, "@vm1-traefik", "--release")
	if strings.Contains(out, "source") || strings.Contains(out, "alias") || !strings.Contains(out, "release") {
		t.Errorf("release from its source (%d):\n%s", code, out)
	}

	// devopsy's flags for servers, without a target, say so.
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), withHome, "--rollback")
	if code == 0 || !strings.Contains(out, "devopsy: error: --rollback needs a target\ndevopsy: | to fix it:\ndevopsy: | name one of this project's: @main, @vm1-traefik\n") {
		t.Errorf("--rollback without a target (%d):\n%s", code, out)
	}
	// One that needs only a server asks for a server; in a session on a server, by its
	// address, to run from the operator's machine.
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), withHome, "--server-setup")
	if code == 0 || !strings.Contains(out, "devopsy: error: --server-setup needs a server\ndevopsy: | to fix it:\ndevopsy: | name one of this project's: @main, @vm1-traefik\n") {
		t.Errorf("--server-setup without a server (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), append(withHome, remote.ServerEnv+"=devopsy@vm1:"), "--server-setup")
	if code == 0 || !strings.Contains(out, "devopsy: | to fix it:\ndevopsy: | run it "+vocab.Operator.From+", by this server's address:\ndevopsy: | $ devopsy @devopsy@vm1: --server-setup\n") {
		t.Errorf("--server-setup without a server, in a session on one (%d):\n%s", code, out)
	}
	// --release without one runs in place, from defaults:, which this
	// project has none of.
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), withHome, "--release")
	if code == 0 || !strings.Contains(out, "devopsy: error: the project has no release steps under defaults:") || !strings.Contains(out, "release to a target instead, its address before --release") {
		t.Errorf("--release without a target (%d):\n%s", code, out)
	}

	// Outside a project the target resolves (help needs no SSH).
	out, code = runDevopsy(t, t.TempDir(), withHome, "@vm1-traefik", "--help")
	if code != 0 || !strings.Contains(out, "Where each runs:") {
		t.Errorf("outside a project (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), env, "@missing", "ps")
	if code == 0 || !strings.Contains(out, "vm1-traefik") {
		t.Errorf("missing target (%d):\n%s", code, out)
	}
}

// No session forwards the operator's agent, whatever an ssh config says
// (Host * with ForwardAgent yes, say): devopsy's -o ForwardAgent=no comes
// before the config files, and ssh keeps the first value; only
// --ssh-option ForwardAgent=yes, before it, forwards it. Real ssh, -G:
// it resolves the options and never connects.
func TestSessionsForwardNoAgent(t *testing.T) {
	t.Parallel()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh")
	}
	tmp := t.TempDir()
	cfg := filepath.Join(tmp, "config")
	write(t, cfg, "Host *\n  ForwardAgent yes\n", 0o644)
	g := filepath.Join(tmp, "gssh")
	write(t, g, "#!/bin/sh\nexec "+ssh+" -F "+cfg+" -G \"$@\"\n", 0o755)
	for _, c := range []struct {
		opts []string
		want string
	}{{nil, "forwardagent no"}, {[]string{"--ssh-option", "ForwardAgent=yes"}, "forwardagent yes"}} {
		out, code := runDevopsy(t, tmp, []string{"DEVOPSY_SSH_COMMAND=" + g}, append(c.opts, "@devopsy@vm1.example.com", "--shell-host")...)
		if !strings.Contains(out, "\n"+c.want+"\n") {
			t.Errorf("%q: want %s (%d):\n%s", c.opts, c.want, code, out)
		}
	}
}

// A target's host can come from the project's .env, read before connecting.
// Every session, a compose command's too, bounds its connection (a
// connect timeout, keepalives counted in beats), after
// DEVOPSY_SSH_COMMAND's own options, which win: ssh keeps the first value.
func TestTargetHostFromDotenv(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@from-dotenv\n", 0o644)
	// echo stands in for ssh: it prints the destination.
	out, code := runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=echo -o ConnectTimeout=5"}, "@prod", "ps")
	if code != 0 || !strings.Contains(out, "-o ConnectTimeout=5 -o ClearAllForwardings=yes -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o ForwardAgent=no -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -T devopsy@from-dotenv sh -c") {
		t.Errorf("(%d):\n%s", code, out)
	}
	// --ssh-option, first and repeatable like -v, goes after
	// DEVOPSY_SSH_COMMAND's options and before devopsy's, so it wins over
	// devopsy's and loses to the variable's.
	out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=echo -o ConnectTimeout=5"}, "--ssh-option", "ForwardAgent=yes", "-v", "--ssh-option", "IdentityFile=/k", "@prod", "ps")
	if code != 0 || !strings.Contains(out, "-o ConnectTimeout=5 -o ForwardAgent=yes -o IdentityFile=/k -o ClearAllForwardings=yes") {
		t.Errorf("--ssh-option (%d):\n%s", code, out)
	}
	// Only key=value, as ssh's -o takes it: never another argument of ssh's.
	for _, bad := range [][]string{{"--ssh-option"}, {"--ssh-option", "-A"}, {"--ssh-option", "ForwardAgent"}, {"--ssh-option", "Forward Agent=yes"}} {
		out, code := runDevopsy(t, project, nil, append(bad, "@prod", "ps")...)
		if code != cli.UsageCode || !strings.Contains(out, "it takes key=value, as ssh's -o does") {
			t.Errorf("%q (%d):\n%s", bad, code, out)
		}
	}
	// A server's port goes to ssh as -p, after DEVOPSY_SSH_COMMAND's
	// options: one there that sets another port (ssh -G says so) is
	// refused before connecting.
	// As ssh: -G resolves the port to -p's, else 22, so a -G without the
	// server's -p would be refused; a session prints its arguments.
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@from-dotenv:5369\n", 0o644)
	gssh := filepath.Join(tmp, "gssh")
	write(t, gssh, "#!/bin/sh\ncase \" $* \" in *\" -G \"*) port=22; prev=; for a; do [ \"$prev\" = -p ] && port=$a; prev=$a; done; echo \"port $port\"; exit 0 ;; esac\nprintf '%s\\n' \"$*\"\n", 0o755)
	out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=" + gssh}, "@prod", "ps")
	if code != 0 || !strings.Contains(out, " -T -p 5369 devopsy@from-dotenv sh -c") || strings.Contains(out, "names port") {
		t.Errorf("a port (%d):\n%s", code, out)
	}
	ssh := filepath.Join(tmp, "ssh")
	// As ssh -G: the port from a -p 22 or -o Port=22 it is given, else the
	// server's.
	write(t, ssh, "#!/bin/sh\ncase \" $* \" in *\" -G \"*) case \" $* \" in *\" -p 22 \"*|*\" Port=22 \"*) echo 'port 22' ;; *) echo 'port 5369' ;; esac ;; *) echo \"$@\" ;; esac\n", 0o755)
	// --ssh-option's go to ssh -G too: what ssh resolves is what the
	// sessions use.
	for _, c := range []struct {
		env  string
		args []string
	}{{ssh + " -p 22", nil}, {ssh, []string{"--ssh-option", "Port=22"}}} {
		out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=" + c.env}, append(c.args, "@prod", "ps")...)
		if code == 0 || strings.Contains(out, "sh -c") ||
			!strings.Contains(out, "devopsy: error: server \"devopsy@from-dotenv:5369\" names port 5369, and ssh would connect to 22\n") ||
			!strings.Contains(out, "take the port out of DEVOPSY_SSH_COMMAND or --ssh-option, or out of the server") {
			t.Errorf("a port %q %q overrides (%d):\n%s", c.env, c.args, code, out)
		}
	}
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=ssh://devopsy@from-dotenv\n", 0o644)
	out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=echo"}, "@prod", "ps")
	if code == 0 || strings.Contains(out, "sh -c") || !strings.Contains(out, "devopsy: error: server \"ssh://devopsy@from-dotenv\": not [user@]host[:port]\n") {
		t.Errorf("not a server (%d):\n%s", code, out)
	}
}

// A checkout's build (scripts/devopsy's, as the tests') never replaces itself: its refusal names
// the checkout.
func TestUpgradeDevelopmentBuild(t *testing.T) {
	t.Parallel()
	out, code := runDevopsy(t, t.TempDir(), nil, "--upgrade")
	if repo, _ := filepath.Abs("../.."); code != 1 || !strings.Contains(out, repo) {
		t.Errorf("(%d):\n%s", code, out)
	}
	out, _ = runDevopsy(t, t.TempDir(), nil, "--help")
	if !strings.Contains(out, "--upgrade") {
		t.Errorf("help does not list --upgrade:\n%s", out)
	}
}

// A release's devopsy-target.env: devopsy's own lines, then the config's, each under a comment
// naming the config key that set it and its file by its base name (the operator's paths stay
// off the server), a line whose origin is unknown under none.
func TestTargetEnv(t *testing.T) {
	t.Parallel()
	tg := &remote.Target{Name: "prod", Env: map[string]string{"DEVOPSY_DOMAINS": "example.org"}}
	got := string(targetEnv(tg, "app-prod", "0123abc"))
	for _, want := range []string{"COMPOSE_PROJECT_NAME='app-prod'\n", "DEVOPSY_RELEASE_COMMIT='0123abc'\n", "DEVOPSY_DOMAINS='example.org'\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, cli.OriginMarker) {
		t.Errorf("an origin over a line with none:\n%s", got)
	}
	// The lines devopsy writes itself are the ones the list names, each of them and no
	// other: the variables check tells a config line from them by that list.
	child := &remote.Target{Name: "dev", Address: "vm1:b/dev", Instance: "b", Project: &remote.Project{Name: "app", Instances: true},
		Parent: "prod", ParentTarget: &remote.Target{Name: "prod", Address: "vm1:b/prod"}}
	var own []string
	for _, line := range strings.Split(string(targetEnv(child, "app-b-dev", "0123abc")), "\n") {
		if k, _, ok := strings.Cut(line, "="); ok {
			own = append(own, k)
		}
	}
	if want := append(slices.Clone(remote.TargetWhereLines), remote.TargetCommitLine); !slices.Equal(own, want) || slices.ContainsFunc(own, func(k string) bool { return !remote.TargetOwnLine(k) }) {
		t.Errorf("devopsy's own lines of a release's file are %v, the list's %v", own, want)
	}
	file := filepath.Join(t.TempDir(), "app", ".devopsy", "config.yaml")
	local := filepath.Join(filepath.Dir(file), "config.local.yaml")
	from := &remote.Target{Name: "pr-12", Pattern: "pr-*", Instance: "b",
		Env: map[string]string{"A": "from defaults", "B": "from the instance", "C": "its own", "D": "local"},
		From: map[string]string{
			"env.A": "defaults in " + file,
			"env.B": "instances: b in " + file,
			"env.C": file,
			"env.D": "instances: b in " + local,
		}}
	got = string(targetEnv(from, "app-b-pr-12", ""))
	// Its header names the config, no one file or key of it: the lines under it come from
	// defaults:, an instance's entry and the local file too, each saying which.
	if header := "# Written by devopsy from the project's config, for the \"pr-12\" environment.\n# Do not edit: change the config and release again, or override in shared/.env.\n"; !strings.HasPrefix(got, header) {
		t.Errorf("the file's header, want:\n%s\ngot:\n%s", header, got)
	}
	lines := "# From defaults in config.yaml\nA='from defaults'\n" +
		"# From instances: b in config.yaml\nB='from the instance'\n" +
		"# From environments: pr-* in config.yaml\nC='its own'\n" +
		"# From instances: b in config.local.yaml\nD='local'\n"
	if !strings.HasSuffix(got, lines) || strings.Contains(got, filepath.Dir(file)) {
		t.Errorf("the config's lines and their origins, want the file to end with:\n%s\ngot:\n%s", lines, got)
	}
	// Outside git there is no commit; a target's own value wins.
	if got := string(targetEnv(tg, "", "")); strings.Contains(got, "DEVOPSY_RELEASE_COMMIT") {
		t.Errorf("no commit:\n%s", got)
	}
	tg.Env["DEVOPSY_RELEASE_COMMIT"] = "pinned"
	if got := string(targetEnv(tg, "", "0123abc")); strings.Count(got, "DEVOPSY_RELEASE_COMMIT") != 1 || !strings.Contains(got, "'pinned'") {
		t.Errorf("target override:\n%s", got)
	}
}

// With -v, each SSH session is printed; with -vv, also its script, the
// project's secrets masked. devopsy on the server is verbose too.
func TestRemoteVerbose(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nsecrets: [DB_PASSWORD]\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DB_PASSWORD=dotenv-secret-value\n", 0o644)
	// true stands in for ssh: only devopsy's own output remains.
	env := []string{"DEVOPSY_SSH_COMMAND=true", "DEVOPSY_SERVER=devopsy@server"}
	out, code := runDevopsy(t, project, env, "-vv", "@prod", "exec", "db", "dotenv-secret-value")
	if code != 0 || !strings.Contains(out, "devopsy: debug: ssh -T devopsy@server\ndevopsy: trace: running:\n") ||
		!strings.Contains(out, "DEVOPSY_VERBOSE=1 COMPOSE_PROJECT_NAME=") ||
		!strings.Contains(out, "'exec' 'db' '***'") || strings.Contains(out, "dotenv-secret-value") {
		t.Errorf("-vv (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, project, env, "-v", "@prod", "exec", "db", "dotenv-secret-value")
	if code != 0 || !strings.Contains(out, "devopsy: debug: ssh -T devopsy@server\n") || strings.Contains(out, "running:") {
		t.Errorf("-v (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=true", "DEVOPSY_SERVER=devopsy@server"}, "@prod", "ps")
	if code != 0 || out != "" {
		t.Errorf("not verbose by default (%d):\n%s", code, out)
	}
}

// --vars end to end, with an ssh that runs the script in the test.
func TestRemoteVars(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// ssh [options] -T <host> 'sh -c <script>': run the last argument here.
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	// The server's release root is its home, tmp.
	server := filepath.Join(tmp, "app", "prod")
	project := filepath.Join(tmp, "src", "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nsecrets: [REG_PASSWORD, TOK*]\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@server\nREG_USER=deploy\nREG_PASSWORD='p@ss word'\nSITE_NAME=shop\n", 0o644)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
	// runEnv runs devopsy with extra in its environment as well, run without.
	runEnv := func(extra []string, stdin string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = slices.Concat([]string{"DEVOPSY_HOME=" + t.TempDir()}, env, extra)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	run := func(stdin string, args ...string) (string, int) {
		t.Helper()
		return runEnv(nil, stdin, args...)
	}

	// From the project's .env, then from stdin, each set saying where its values came from.
	if out, code := run("", "@prod", "--vars", "set", "REG_USER", "REG_PASSWORD"); code != 0 || !strings.Contains(out, "devopsy: REG_USER, REG_PASSWORD saved on @prod\ndevopsy: | the values from .devopsy/.env\n") || strings.Contains(out, server) {
		t.Fatalf("set (%d):\n%s", code, out)
	}
	if out, code := run("from-stdin\n", "@prod", "--vars", "set", "TOKEN"); code != 0 || !strings.Contains(out, "devopsy: TOKEN saved on @prod\ndevopsy: | the value from stdin\n") {
		t.Fatalf("set from stdin (%d):\n%s", code, out)
	}
	got, _ := os.ReadFile(filepath.Join(server, "shared", ".env"))
	if want := "REG_USER='deploy'\nREG_PASSWORD='p@ss word'\nTOKEN='from-stdin'\n"; string(got) != want {
		t.Fatalf(".env\n got %q\nwant %q", got, want)
	}

	// Secrets masked: the local config's, and the release's on the server.
	write(t, filepath.Join(server, "current", ".devopsy", "config.yaml"), "project: app\nsecrets: [REG_USER]\n", 0o644)
	if out, code := run("", "@prod", "--vars"); code != 0 || !strings.Contains(out, "REG_PASSWORD='***'\nREG_USER='***'\nTOKEN='***'\n") || strings.Contains(out, "p@ss") {
		t.Fatalf("list (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--vars", "--show"); code != 0 || !strings.Contains(out, "REG_PASSWORD='p@ss word'\nREG_USER='deploy'\nTOKEN='from-stdin'\n") {
		t.Fatalf("list --show (%d):\n%s", code, out)
	}
	// The value alone on stdout; where it comes from on stderr.
	if out, code := run("", "@prod", "--vars", "get", "REG_PASSWORD"); code != 0 || out != "devopsy: REG_PASSWORD: the value from shared/.env\np@ss word\n" {
		t.Fatalf("get (%d): %q", code, out)
	}
	// FORCE_COLOR set here: colors forced, and exported into the session
	// as devopsy's own (the fake runs it here: the remote script's own
	// output is colored).
	cmd := exec.Command(binary, "@prod", "--vars")
	cmd.Dir = project
	cmd.Env = append([]string{"DEVOPSY_HOME=" + t.TempDir(), "FORCE_COLOR=1"}, env...)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "\x1b[") {
		t.Errorf("FORCE_COLOR: %v\n%q", err, out)
	}
	if out, code := run("", "@prod", "--vars", "unset", "TOKEN"); code != 0 || !strings.Contains(out, "devopsy: TOKEN removed from @prod\n") {
		t.Fatalf("unset (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--vars", "get", "TOKEN"); code == 0 || !strings.Contains(out, "TOKEN is not set") {
		t.Fatalf("get unset (%d):\n%s", code, out)
	}
	// The caller's environment wins over the project's .env, an empty value included, and the
	// set says which keys came from where, which are empty, and which won over another value
	// in the file (SITE_NAME's same value is no other).
	if out, code := runEnv([]string{"REG_USER=", "REG_PASSWORD=shell", "SITE_NAME=shop", "TOKEN=t1", "OTHER=t2"}, "", "@prod", "--vars", "set", "REG_USER", "REG_PASSWORD", "SITE_NAME", "TOKEN", "OTHER"); code != 0 ||
		!strings.Contains(out, "devopsy: REG_USER, REG_PASSWORD, SITE_NAME, TOKEN, OTHER saved on @prod\n"+
			"devopsy: | REG_USER: an empty value from an environment variable, not the one in .devopsy/.env\n"+
			"devopsy: | REG_PASSWORD: the value from an environment variable, not the one in .devopsy/.env\n"+
			"devopsy: | SITE_NAME, TOKEN, OTHER: the values from environment variables\n") {
		t.Fatalf("set from the caller's environment (%d):\n%s", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(server, "shared", ".env")); !strings.Contains(string(got), "REG_USER=''\nREG_PASSWORD='shell'\n") {
		t.Fatalf(".env after the caller's values: %q", got)
	}

	// --help anywhere after --vars only explains; --show is for the list
	// and set.
	if out, code := run("", "@prod", "--vars", "set", "--help"); code != 0 || !strings.Contains(out, "Usage: devopsy @<target> --vars") {
		t.Fatalf("set --help (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--vars", "get", "--show", "TOKEN"); code == 0 || !strings.Contains(out, "--show applies to the list and to set") {
		t.Fatalf("get --show (%d):\n%s", code, out)
	}
	// Without a terminal, --show still reads stdin.
	if out, code := run("shown\n", "@prod", "--vars", "set", "--show", "SHOWN"); code != 0 {
		t.Fatalf("set --show (%d):\n%s", code, out)
	}
	if out, _ := run("", "@prod", "--vars", "get", "SHOWN"); !strings.HasSuffix(out, "\nshown\n") {
		t.Fatalf("get SHOWN: %q", out)
	}

	// A name like a secret's that secrets: does not list: refused without
	// a terminal.
	if out, code := run("x\n", "@prod", "--vars", "set", "API_KEY"); code == 0 || !strings.Contains(out, "API_KEY looks like a secret") {
		t.Fatalf("unnamed secret (%d):\n%s", code, out)
	}

	// Values never go in arguments: KEY=value, the first form anyone types, gets the one that
	// works, the value left to the prompt, each key named and the value of none.
	if out, code := run("", "@prod", "--vars", "set", "A=b", "C=d"); code != 2 || !strings.Contains(out, "--vars set takes no A=b") || !strings.Contains(out, "values never go in arguments") ||
		!strings.Contains(out, "devopsy: | to fix it:\ndevopsy: | give the values in the environment, or type them at the prompts:\ndevopsy: | $ devopsy @prod --vars set A C\n") || strings.Contains(out, "=d") {
		t.Fatalf("value in argument (%d):\n%s", code, out)
	}
	if out, _ := run("", "@prod", "--vars", "set", "--show", "A=b"); !strings.Contains(out, "$ devopsy @prod --vars set --show A\n") {
		t.Errorf("value in argument, --show typed:\n%s", out)
	}
	// A uid is the server's to give: one set by hand could be another tenant's.
	if out, code := run("2000000001\n", "@prod", "--vars", "set", "DEVOPSY_UID"); code == 0 || !strings.Contains(out, "DEVOPSY_UID is devopsy's") {
		t.Errorf("--vars set DEVOPSY_UID (%d):\n%s", code, out)
	}
	// Several keys and no value anywhere: refuse rather than guess.
	if out, code := run("x", "@prod", "--vars", "set", "X1", "X2"); code != 1 || !strings.Contains(out, "devopsy: error: X1 is neither an environment variable nor in .devopsy/.env\ndevopsy: | stdin can only give one value\n") {
		t.Fatalf("missing values (%d):\n%s", code, out)
	}

	// An alias never takes values from the project's .env.
	home := t.TempDir()
	box := filepath.Join(tmp, "box", "live")
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  box: {project: box, to: \"devopsy@server:live\"}\n", 0o644)
	env = append(env, "DEVOPSY_HOME="+home)
	if out, code := run("other\n", "@box", "--vars", "set", "REG_USER"); code != 0 || !strings.Contains(out, "devopsy: | the value from stdin\n") {
		t.Fatalf("user-level set (%d):\n%s", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(box, "shared", ".env")); string(got) != "REG_USER='other'\n" {
		t.Fatalf("user-level .env %q", got)
	}
}

func TestCompletion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dot := filepath.Join(root, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: busybox\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\n## Description: Roll out\n", 0o755)
	// docker's own completion, as cobra prints it: compose commands, one
	// clashing with the project's deploy.
	bin := t.TempDir()
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n[ \"$1\" = __complete ] || exit 1\nprintf 'deploy\\tcompose deploy\\nup\\tCreate and start containers\\n:4\\n'\n", 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin"}

	out, code := runDevopsy(t, root, env, "--complete", "")
	want := "@prod\tenvironment\ttarget\ndeploy\tRoll out\tproject\nup\tCreate and start containers\tcompose\n:4\n"
	if code != 0 || out != want {
		t.Fatalf("--complete (%d):\n%s", code, out)
	}
	// One candidate a line, value, description and group, whatever lines a flag's help
	// description takes: a shell reads each line as a candidate.
	for _, words := range [][]string{{"-"}, {"@prod", "-"}, {"--ai-skill", ""}} {
		out, _ = runDevopsy(t, root, env, append([]string{"--complete"}, words...)...)
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		for _, l := range lines[:len(lines)-1] {
			if f := strings.Split(l, "\t"); len(f) != 3 || f[0] == "" || f[2] == "" {
				t.Errorf("--complete %q: a line no candidate: %q", words, l)
			}
		}
	}
	out, _ = runDevopsy(t, root, env, "--complete", "deploy", "")
	if out != ":0\n" {
		t.Fatalf("a project command's arguments are files:\n%s", out)
	}

	out, code = runDevopsy(t, root, nil, "--completion", "fish")
	if code != 0 || !strings.Contains(out, "devopsy --complete") {
		t.Fatalf("--completion fish (%d):\n%s", code, out)
	}
	if _, code = runDevopsy(t, root, nil, "--completion", "tcsh"); code != 2 {
		t.Fatalf("--completion tcsh: %d", code)
	}
}

// --ai-skill prints the embedded skill, or the stub, and install writes
// it: the project's with its link for Claude Code, --global the home's.
func TestAISkill(t *testing.T) {
	t.Parallel()
	out, code := runDevopsy(t, t.TempDir(), nil, "--ai-skill")
	if code != 0 || !strings.HasPrefix(out, "---\nname: devopsy\n") || !strings.Contains(out, "## compose.yaml") {
		t.Fatalf("--ai-skill (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), nil, "--ai-skill", "--stub")
	if code != 0 || !strings.Contains(out, "devopsy: stub") {
		t.Fatalf("--ai-skill --stub (%d):\n%s", code, out)
	}
	if out, code = runDevopsy(t, t.TempDir(), nil, "--ai-skill", "print"); code != 2 || !strings.Contains(out, "--ai-skill takes no print") {
		t.Fatalf("--ai-skill print (%d):\n%s", code, out)
	}

	// Resolved: the binary prints the path as it finds the directory.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// From a subdirectory of a project, into the project: a skill in a
	// subdirectory is one no agent reads.
	write(t, filepath.Join(dir, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	sub := filepath.Join(dir, "web")
	os.MkdirAll(sub, 0o755)
	out, code = runDevopsy(t, sub, nil, "--ai-skill", "install")
	if code != 0 || !strings.Contains(out, "wrote "+filepath.Join(dir, ".agents/skills/devopsy/SKILL.md")+", linked from "+filepath.Join(dir, ".claude/skills/devopsy")) {
		t.Fatalf("install (%d):\n%s", code, out)
	}
	if _, err := os.Readlink(filepath.Join(dir, ".claude/skills/devopsy")); err != nil {
		t.Error(err)
	}
	home, _ := filepath.EvalSymlinks(t.TempDir())
	out, code = runDevopsy(t, dir, []string{"HOME=" + home}, "--ai-skill", "install", "--global", "--stub")
	if code != 0 || !strings.Contains(out, "wrote "+filepath.Join(home, ".agents/skills/devopsy/SKILL.md")) {
		t.Fatalf("install --global (%d):\n%s", code, out)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".claude/skills/devopsy/SKILL.md")); !strings.Contains(string(data), "devopsy: stub") {
		t.Errorf("the global stub through its link:\n%s", data)
	}
}

// release and rollback run the environment's steps in phases: before
// (local, then remote in the current release), the upload, prepare (in the
// new release), the check of compose's required variables, the switch, run,
// after (remote, then local). With an ssh that runs the scripts here.
func TestReleaseSteps(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	// GNU mv -T, which macOS lacks: replace the symlink, never move into it.
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n", 0o755)
	// The server's release root is its home, tmp.
	server := filepath.Join(tmp, "app", "prod")
	project := filepath.Join(tmp, "src", "app")
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n    environment:\n      SECRET: ${SECRET:?generated by secrets}\n      NEEDED: ${NEEDED:?set it per environment}\n", 0o644)
	targets := "project: app\nenvironments:\n prod:\n  mode: image\n  env:\n    SITE: one\n" +
		"  release:\n    before: [local: check, remote: mark before]\n    prepare: secrets\n    run: deploy --fast\n    after: [remote: mark after, local: -v done]\n"
	write(t, filepath.Join(dot, "config.yaml"), targets, 0o644)
	write(t, filepath.Join(dot, ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(dot, "commands", "check"), "#!/bin/sh\n## Run: local\necho \"check target=$DEVOPSY_TARGET env=$DEVOPSY_ENVIRONMENT instance=$DEVOPSY_INSTANCE command=$DEVOPSY_COMMAND_TARGET site=$SITE\"\nexit ${FAIL_BEFORE:-0}\n", 0o755)
	write(t, filepath.Join(dot, "commands", "mark"), "#!/bin/sh\necho \"mark $*\"\n", 0o755)
	write(t, filepath.Join(dot, "commands", "secrets"), "#!/bin/sh\n[ -z \"${FAIL_SECRETS:-}\" ] || exit \"$FAIL_SECRETS\"\ngrep -q '^SECRET=' \"$DEVOPSY_PROJECT_DIR/.env\" || echo SECRET=generated >> \"$DEVOPSY_PROJECT_DIR/.env\"\n", 0o755)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\n## Run: target\necho \"deploy $* in $(basename \"$(readlink \"$DEVOPSY_PROJECT_DIR/..\" 2>/dev/null || dirname \"$DEVOPSY_PROJECT_DIR\")\")\"\n[ \"$1\" = --back ] || exit ${FAIL_REMOTE:-0}\n", 0o755)
	write(t, filepath.Join(dot, "commands", "done"), "#!/bin/sh\n## Run: local\n## Needs: target\necho \"after ran at=$DEVOPSY_COMMAND_TARGET target=$DEVOPSY_TARGET\"\n", 0o755)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
	run := func(extra []string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = append(append([]string{"DEVOPSY_HOME=" + t.TempDir()}, env...), extra...)
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	current := func() string {
		l, _ := os.Readlink(filepath.Join(server, "current"))
		return l
	}

	if out, code := run(nil, "@prod", "--release", "deploy"); code != 2 || !strings.Contains(out, "--release takes no deploy") {
		t.Fatalf("release with a command (%d):\n%s", code, out)
	}

	// Commands' scopes: a local one never runs on the server, as a step or
	// a word, refused before connecting.
	write(t, filepath.Join(dot, "config.yaml"), strings.Replace(targets, "run: deploy --fast", "run: check", 1), 0o644)
	if out, code := run(nil, "@prod", "--release"); code == 0 || !strings.Contains(out, "a remote step: check runs only "+vocab.Operator.On) {
		t.Fatalf("local command as a remote step (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dot, "config.yaml"), strings.Replace(targets, "local: -v done", "local: -v deploy", 1), 0o644)
	// Its refusal ends the output: the command typed on a target, a
	// typed command's fix, is not what fixes a step.
	if out, code := run(nil, "@prod", "--release"); code == 0 || !strings.HasSuffix(out, "devopsy: error: a local step: deploy runs only on a target (## Run: target in "+filepath.Join(dot, "commands", "deploy")+")\n") {
		t.Fatalf("target command as a local step (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dot, "config.yaml"), targets, 0o644)
	if out, code := run(nil, "@prod", "check"); code == 0 || !strings.Contains(out, "check runs only "+vocab.Operator.On) {
		t.Fatalf("local command on a target (%d):\n%s", code, out)
	}
	// A local command that needs an address runs on the operator's machine
	// with it, as typed, and nothing of the target's.
	write(t, filepath.Join(dot, "commands", "addr"), "#!/bin/sh\n## Run: local\n## Needs: target\necho \"addr=$DEVOPSY_COMMAND_TARGET target=$DEVOPSY_TARGET env=$DEVOPSY_ENVIRONMENT instance=$DEVOPSY_INSTANCE site=$SITE $*\"\n", 0o755)
	write(t, filepath.Join(dot, "commands", "tunnel"), "#!/bin/sh\n## Run: local\n## Needs: server\necho \"tunnel=$DEVOPSY_COMMAND_TARGET\"\n", 0o755)
	if out, code := run(nil, "@prod", "addr", "x"); code != 0 || !strings.Contains(out, "addr=prod target= env= instance= site= x") {
		t.Fatalf("local command with a target (%d):\n%s", code, out)
	}
	if out, code := run(nil, "addr"); code == 0 || !strings.Contains(out, "addr needs a target") {
		t.Fatalf("local command without its target (%d):\n%s", code, out)
	}
	for _, a := range []string{"devopsy@server:", "prod"} {
		if out, code := run(nil, "@"+a, "tunnel"); code != 0 || !strings.Contains(out, "tunnel="+a+"\n") {
			t.Fatalf("local command with a server, @%s (%d):\n%s", a, code, out)
		}
	}
	if _, err := os.Stat(server); !os.IsNotExist(err) {
		t.Fatalf("local commands touched the server: %v", err)
	}

	// A variable named like a secret that secrets: does not list stops
	// the release before anything runs, --yes or not; public: lets it go.
	if out, code := run(nil, "@prod", "--release", "--yes"); code == 0 || !strings.Contains(out, "devopsy: error: SECRET looks like a secret, but secrets: does not list it\n") || strings.Contains(out, "check target") {
		t.Fatalf("unnamed secret (%d):\n%s", code, out)
	}
	targets = "public: [SECRET]\n" + targets
	write(t, filepath.Join(dot, "config.yaml"), targets, 0o644)

	// A failing local before step stops before the server. Local steps get
	// the target's env, never its address unless they need it: a set
	// DEVOPSY_TARGET means a release on a server.
	if out, code := run([]string{"FAIL_BEFORE=3"}, "@prod", "--release"); code == 0 || !strings.Contains(out, "check target= env= instance= command= site=one") || !strings.Contains(out, "nothing changed on @prod") {
		t.Fatalf("before failure (%d):\n%s", code, out)
	}
	if _, err := os.Stat(server); !os.IsNotExist(err) {
		t.Fatalf("before failure touched the server: %v", err)
	}

	// The upload refuses a release root that is not the deploy user's yet, before it takes a
	// lock or makes anything there, naming --server-setup.
	missing, settings := filepath.Join(tmp, "srv", "releases"), t.TempDir()
	write(t, filepath.Join(settings, "config.yaml"), "releases:\n  root: "+missing+"\n", 0o644)
	if out, code := run([]string{"DEVOPSY_HOME=" + settings}, "@prod", "--release"); code == 0 || !strings.Contains(out, "devopsy: error: the release root "+missing+" is missing: nothing released\n") ||
		!strings.Contains(out, "$ devopsy @devopsy@server: --server-setup\n") || strings.Contains(out, "deploy --fast") || fileExists(filepath.Dir(missing)) {
		t.Fatalf("a missing release root (%d):\n%s", code, out)
	}

	// prepare generates SECRET; NEEDED is missing: listed with compose's words, nothing live.
	out, code := run(nil, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "error: compose needs NEEDED, which is not set\n") || !strings.Contains(out, "| compose says: required variable NEEDED is missing a value: set it per environment\n") || strings.Contains(out, "SECRET ") || !strings.Contains(out, "devopsy @prod --vars set") || current() != "" || strings.Contains(out, "deploy --fast") {
		t.Fatalf("missing variable (%d), current %q:\n%s", code, current(), out)
	}
	if !strings.Contains(out, "remote before steps skipped") {
		t.Errorf("first release ran remote before steps:\n%s", out)
	}
	// One error, compose's, then the outcome: never a second error repeating it.
	if strings.Count(out, "devopsy: error: ") != 1 || !regexp.MustCompile(`\ndevopsy: release \d+ not made current: nothing live changed, and the release stays on the server, marked failed\n$`).MatchString(out) {
		t.Errorf("a release the variables check refused, not ending on its outcome alone:\n%s", out)
	}
	// A prepare step that fails, which says nothing of devopsy's: the error names it.
	if out, code := run([]string{"FAIL_SECRETS=5"}, "@prod", "--release"); code != 5 || strings.Count(out, "devopsy: error: ") != 1 ||
		!regexp.MustCompile(`\ndevopsy: error: release \d+ not made current: its prepare step 'devopsy secrets' failed \(5\)\ndevopsy: \| nothing live changed, and the release stays on the server, marked failed\n$`).MatchString(out) {
		t.Errorf("a failed prepare step (%d):\n%s", code, out)
	} else {
		// Out of the way of the releases counted below.
		os.RemoveAll(filepath.Join(server, "releases", regexp.MustCompile(`release (\d+) not made current`).FindStringSubmatch(out)[1]))
	}
	if data, _ := os.ReadFile(filepath.Join(server, "shared", ".env")); !strings.Contains(string(data), "SECRET=generated") {
		t.Fatalf("prepare did not run: %q", data)
	}

	write(t, filepath.Join(server, "shared", ".env"), "SECRET=generated\nNEEDED=1\n", 0o644)
	out, code = run(nil, "@prod", "--release")
	if code != 0 || !strings.Contains(out, "deploy --fast in") || !strings.Contains(out, "mark after") || !strings.Contains(out, "after ran at=devopsy@server:prod target=\n") {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	first := current()
	if first == "" {
		t.Fatal("no current release")
	}

	// Both runs are logged on the server, in their releases, the failed one
	// too.
	out, code = run(nil, "@prod", "--log")
	if code != 0 || !strings.Contains(out, "devopsy dev: release of devopsy@server:prod") || !strings.Contains(out, "deploy --fast in") || !strings.Contains(out, "release exited 0") {
		t.Fatalf("--log (%d):\n%s", code, out)
	}
	entries, _ := os.ReadDir(filepath.Join(server, "releases"))
	if len(entries) != 2 {
		t.Fatalf("releases: %v", entries)
	}
	if out, code := run(nil, "@prod", "--log", entries[0].Name()); code != 0 || !strings.Contains(out, "required variable NEEDED is missing a value: set it per environment") || !strings.Contains(out, "release exited 1") {
		t.Fatalf("--log <id> (%d):\n%s", code, out)
	}
	// The upload's answer, the release's id on its stdout, is a result, never a line of the
	// log; nor is the server's log's heading, which a release that never went live has none
	// of.
	if out, _ := run(nil, "@prod", "--log", entries[0].Name()); regexp.MustCompile(`(?m)^\S+ \S+ [0-9]{14}$`).MatchString(out) || strings.Contains(out, remote.LogAnchor) {
		t.Errorf("--log of a release that never went live:\n%s", out)
	}
	// An id no release starts with is refused with the ids there are, and nothing after it.
	if out, code := run(nil, "@prod", "--log", "1999"); code != 1 || !strings.Contains(out, "devopsy: error: no release starting with 1999 in ") || !strings.Contains(out, "devopsy: | its releases: "+entries[1].Name()+" "+entries[0].Name()+"\n") || strings.Contains(out, remote.LogAnchor) {
		t.Errorf("--log of no release (%d):\n%s", code, out)
	}

	// A failing run goes back to the previous release and restarts it with
	// its own run step, from its own config: the first release has no
	// rollback:, so its release: one, whatever the checkout says now. After
	// steps are skipped; remote before steps ran in it.
	// Before going back, what the failed release's containers were left as
	// goes into the server's log: each one's state, then the health checks
	// and logs of those neither running and healthy nor exited 0 (a
	// restarting one, whatever its last exit code).
	write(t, filepath.Join(dot, "config.yaml"), targets+"  rollback: deploy --back\n", 0o644)
	out, code = run([]string{"FAIL_REMOTE=4", `FAKE_PS=app-prod-web-1 web running 0 unhealthy\napp-prod-db-1 db running 0 healthy\napp-prod-init-1 init exited 0 \napp-prod-cron-1 cron exited 2 \napp-prod-worker-1 worker restarting 0 \n`, `FAKE_HEALTH=18:15:01 exit 1: "connection refused\\n"`}, "@prod", "--release")
	if code != 4 || !strings.Contains(out, "mark before") || !strings.Contains(out, "current is back to") || !strings.Contains(out, "with its own run step") || strings.Contains(out, "deploy --back in") || strings.Count(out, "deploy --fast in") < 2 || strings.Contains(out, "after ran") || current() != first {
		t.Fatalf("run failure (%d), current %s, want %s:\n%s", code, current(), first, out)
	}
	report := "devopsy: the containers when 'devopsy deploy --fast' failed:\ndevopsy: | web: running, unhealthy\ndevopsy: | db: running, healthy\ndevopsy: | init: exited (0)\ndevopsy: | cron: exited (2)\ndevopsy: | worker: restarting (0)\n" +
		"devopsy: the last health checks of app-prod-web-1:\ndevopsy: | 18:15:01 exit 1: \"connection refused\\n\" app-prod-web-1\n" +
		"devopsy: the last health checks of app-prod-cron-1:\ndevopsy: | 18:15:01 exit 1: \"connection refused\\n\" app-prod-cron-1\n" +
		"devopsy: the last health checks of app-prod-worker-1:\ndevopsy: | 18:15:01 exit 1: \"connection refused\\n\" app-prod-worker-1\n" +
		"devopsy: the last logs of web cron worker:\n[compose]"
	if i := strings.Index(out, report); i < 0 || !strings.Contains(out[i:], "[--profile][*][logs][--no-color][--tail][100][web][cron][worker]\n") || i > strings.Index(out, "current is back to") {
		t.Errorf("what the failed run left, before going back:\n%s", out)
	}
	// The outcome is said last, past the restart's own lines: an error naming what failed and
	// what is current (its restart failed too here, FAIL_REMOTE failing every run step), the
	// middle line a warning.
	failedID := regexp.MustCompile(`current is now (\d+)`).FindStringSubmatch(out)
	firstID := strings.TrimSuffix(strings.TrimPrefix(first, "releases/"), "/code")
	end := ""
	if failedID != nil {
		end = "devopsy: error: release " + failedID[1] + " did not stay live: 'devopsy deploy --fast' failed (4)\ndevopsy: | " + firstID + " is current again, but its restart failed: its services may be down\ndevopsy: | see why:\ndevopsy: | $ devopsy @prod --log " + failedID[1] + "\n"
	}
	if failedID == nil || !strings.HasSuffix(out, end) || !strings.Contains(out, "devopsy: warning: 'devopsy deploy --fast' failed (4), current is back to "+firstID+"\n") {
		t.Errorf("a failed run's end, want %q last:\n%s", end, out)
	}
	if out, code := run(nil, "@prod", "--log"); code != 0 || !strings.Contains(out, "devopsy: | cron: exited (2)") || !strings.Contains(out, "[logs][--no-color][--tail][100][web][cron][worker]") {
		t.Errorf("--log of the failed run (%d):\n%s", code, out)
	}

	// A run step that failed while Docker does not answer (the machine
	// shutting down, the daemon gone): no restart, which could only fail
	// too, current left on the new release and its activation's mark kept,
	// as one cut off past its switch, which the next release finishes.
	// Without rollback: steps, as first: the rollbacks below go back to
	// the release it leaves.
	write(t, filepath.Join(dot, "config.yaml"), targets, 0o644)
	out, code = run([]string{"FAIL_REMOTE=4", "FAKE_DOCKER_DOWN=1"}, "@prod", "--release")
	if code != 4 || !strings.Contains(out, "Docker does not answer") || strings.Contains(out, "current is back to") || strings.Contains(out, "with its own run step") || current() == first || !fileExists(filepath.Join(server, remote.ActivatingFile)) {
		t.Fatalf("run failure without Docker (%d), current %s:\n%s", code, current(), out)
	}
	if out, code := run(nil, "@prod", "--release"); code != 0 || fileExists(filepath.Join(server, remote.ActivatingFile)) {
		t.Fatalf("the release after it (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dot, "config.yaml"), targets+"  rollback: deploy --back\n", 0o644)

	// rollback: back to the release before, running its own rollback:.
	if out, code := run(nil, "@prod", "--release"); code != 0 || current() == first {
		t.Fatalf("second release (%d):\n%s", code, out)
	}
	second := current()
	if out, code := run(nil, "@prod", "--release"); code != 0 || current() == second {
		t.Fatalf("third release (%d):\n%s", code, out)
	}
	third := current()
	if out, code := run(nil, "@prod", "--rollback"); code != 0 || !strings.Contains(out, "deploy --back in") || current() != second {
		t.Fatalf("rollback (%d), current %s, want %s:\n%s", code, current(), second, out)
	}
	// The release it left is marked: never kept nor rolled back to again.
	if _, err := os.Stat(filepath.Join(server, filepath.Dir(third), remote.RolledBackFile)); err != nil {
		t.Errorf("the release rolled back from is not marked: %v", err)
	}
	if out, code := run(nil, "@prod", "--releases"); code != 0 || !strings.Contains(out, "ROLLED BACK") {
		t.Errorf("--releases (%d):\n%s", code, out)
	}
	// The rollback's log is appended to the restored release's.
	if data, err := os.ReadFile(filepath.Join(server, filepath.Dir(second), remote.LogFile)); err != nil || !strings.Contains(string(data), "release exited 0") || !strings.Contains(string(data), "rollback exited 0") {
		t.Fatalf("rollback log: %v\n%s", err, data)
	}

	// The release rolled back to needs rollback: steps of its own: the
	// one before has none, whatever the checkout has. Nothing changes.
	if out, code := run(nil, "@prod", "--rollback"); code == 0 || !strings.Contains(out, "gives environment prod no rollback run step") || current() != second {
		t.Fatalf("rollback without steps (%d), current %s:\n%s", code, current(), out)
	}

	// Unknown keys are refused, not ignored.
	write(t, filepath.Join(dot, "config.yaml"), strings.Replace(targets, "run:", "runs:", 1), 0o644)
	if out, code := run(nil, "@prod", "--release"); code == 0 || !strings.Contains(out, `unknown key "runs"`) {
		t.Fatalf("unknown key (%d):\n%s", code, out)
	}
}

// markFailing is the environment of a release whose failed mark cannot be made, as on a disk
// with no free inode (touch fails on it), and, with spareToo, whose spare cannot be renamed
// either (mv fails on it).
func markFailing(t *testing.T, s *syncSetup, spareToo bool) []string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "touch"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedFile+"*) echo \"touch: cannot touch '$1': No space left on device\" >&2; exit 1 ;; esac\nexec /usr/bin/touch \"$@\"\n", 0o755)
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			// The mv found after this one (GNU's, for mv -T, on macOS too).
			if spareToo {
				write(t, filepath.Join(bin, "mv"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedSpareFile+"*) echo \"mv: cannot move: Input/output error\" >&2; exit 1 ;; esac\nPATH="+remote.Quote(p)+" exec mv \"$@\"\n", 0o755)
			}
			return []string{"PATH=" + bin + ":" + p}
		}
	}
	return nil
}

// A release that fails on a disk with no free inode is still marked failed, by its spare made
// at its fetch's start (markFailed): before its switch it says so with its error, under set +e
// whatever fails first (not_live); past it, its run step failed, the release before is current
// again and a later rollback never goes to the failed one. Where even the spare cannot be
// renamed, it goes back all the same, the release before's services up and a restore's step's
// taken down, warned that a later rollback may go to it: left current instead, a release
// finishing the cut would make it a rollback's target all the same, its run step failed.
func TestFailedMarkOnAFullDisk(t *testing.T) {
	t.Parallel()
	t.Run("before the switch", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.releaseProd(nil)
		before := s.current("prod")
		write(t, filepath.Join(s.dot, "commands", "nope"), "#!/bin/sh\n## Description: fails\nexit 3\n", 0o755)
		s.envConfig("prod", "{release: {prepare: [nope], run: deploy}}")
		out, code := s.run(markFailing(t, s, false), "@prod", "--release")
		failed, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.FailedFile))
		if code == 0 || s.current("prod") != before || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "not made current") || !strings.Contains(out, ", marked failed") || len(failed) != 1 {
			t.Errorf("a release not made current on a full disk (%d), current %s (was %s), marks %v:\n%s", code, s.current("prod"), before, failed, out)
		}
	})
	t.Run("past the switch", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		conf := filepath.Join(s.dot, "config.yaml")
		write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
		s.releaseProd(nil)
		good := s.current("prod")
		out, code := s.run(append(markFailing(t, s, false), "FAKE_FAIL_ONCE="+filepath.Join(t.TempDir(), "failed-once")), "@prod", "--release")
		failed, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.FailedFile))
		if code == 0 || s.current("prod") != good || len(failed) != 1 || strings.Contains(out, "could not be marked failed") {
			t.Fatalf("a release whose run step failed on a full disk (%d), current %s (was %s), marks %v:\n%s", code, s.current("prod"), good, failed, out)
		}
		s.releaseProd(nil)
		if out, code := s.run(nil, "@prod", "--rollback", "--yes"); code != 0 || s.current("prod") != good {
			t.Errorf("a rollback (%d) went to %s, want %s, the last release that stayed live:\n%s", code, s.current("prod"), good, out)
		}
	})
	t.Run("past the switch with no spare", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("the take (%d):\n%s", code, out)
		}
		s.waitReleaseTars()
		s.logs()
		out, code = s.run(append(markFailing(t, s, true), "FAKE_FAIL_ONCE="+filepath.Join(t.TempDir(), "failed-once")), "@prod", "--snapshots", "restore", m[1], "--yes")
		docker, _ := s.logs()
		if code == 0 || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "could not be marked failed") || !strings.Contains(docker, " down --remove-orphans") || fileExists(filepath.Join(s.root, "shop", "prod", remote.ActivatingFile)) {
			t.Errorf("a restore whose run step failed, its mark not made (%d), what the step started not taken down or left cut:\n%s\n%s", code, out, docker)
		}
	})
}

// A project command calling devopsy @target inherits the local project's
// COMPOSE_PROJECT_NAME, and a shell may export one: the target's own
// name always wins.
func TestNestedRemoteProjectName(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "commands", "nested"), "#!/bin/sh\nexec devopsy @prod ps\n", 0o755)
	out, code := runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=echo"}, "nested")
	if code != 0 || !strings.Contains(out, `COMPOSE_PROJECT_NAME='\''app-prod'\'' exec devopsy`) {
		t.Errorf("(%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=echo", "COMPOSE_PROJECT_NAME=mine"}, "@prod", "ps")
	if code != 0 || !strings.Contains(out, `COMPOSE_PROJECT_NAME='\''app-prod'\'' exec devopsy`) || strings.Contains(out, "mine") {
		t.Errorf("exported COMPOSE_PROJECT_NAME (%d):\n%s", code, out)
	}
}

// --debug targets shows computed targets and where each value came from.
func TestDebugTargets(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dot := filepath.Join(tmp, "app", ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n    labels:\n      - devopsy.shell=true\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\ndefaults:\n  mode: image\n  env:\n    A: one\nenvironments:\n  prod:\n    inherit: [DB]\n    env:\n      B: two\n  dev: {parent: prod}\n", 0o644)
	env := []string{"DEVOPSY_HOME=" + t.TempDir(), "DEVOPSY_SERVER=h"}
	out, code := runDevopsy(t, filepath.Join(tmp, "app"), env, "--debug", "environments", "prod")
	for _, want := range []string{"prod  (", "mode      image  (defaults in ", "env       A='one'  (defaults in " + filepath.Join(dot, "config.yaml"), "env       B='two'  (environments: prod in " + filepath.Join(dot, "config.yaml")} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("missing %q (%d):\n%s", want, code, out)
		}
	}
	if !strings.Contains(out, "inherit   DB  (") {
		t.Errorf("inherit:\n%s", out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env, "--debug", "environments", "dev")
	if code != 0 || !strings.Contains(out, "parent    prod h:prod  (") {
		t.Errorf("parent (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env[:1], "--debug", "environments", "dev")
	if code != 0 || !strings.Contains(out, "parent    prod no server yet") {
		t.Errorf("parent without a server (%d):\n%s", code, out)
	}
	// --sync fails before any connection, with why and its fix.
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env[:1], "@h:dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "devopsy: error: dev's parent, prod, has no server\ndevopsy: | devopsy reads a parent's server from variables only:") ||
		!strings.Contains(out, "devopsy: | to fix it:\ndevopsy: | set prod's server in .devopsy/.env, as the templates do, or before one command, with the server's address in place of {server}: DEVOPSY_SERVER_PROD={server} (or DEVOPSY_SERVER for every environment)\n") {
		t.Errorf("--sync without a parent's server (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env, "--debug")
	if code != 0 || !regexp.MustCompile(`(?m)^environments +dev, prod$`).MatchString(out) || !strings.Contains(out, "web: devopsy.shell=true") {
		t.Errorf("summary (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env, "--debug", "environments", "--yaml")
	if code != 0 || !strings.Contains(out, "prod:\n  target: h:prod\n  server: h\n  path: app/prod\n  mode: image\n") || !strings.Contains(out, "    A: one") ||
		!strings.Contains(out, "  parent:\n    name: prod\n    target: h:prod\n") || !strings.Contains(out, "  inherit:\n    - DB\n") {
		t.Errorf("--yaml (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), env, "--debug", "capabilities")
	if code != 0 || !strings.Contains(out, "open [<service>] [<exec options>...] [-- <command>...]") || !strings.Contains(out, "does not implement it") || !strings.Contains(out, "finish parent|child go|abort") || !strings.Contains(out, "environment:\n    every action gets DEVOPSY_DATA_VOLUMES") {
		t.Errorf("capabilities (%d):\n%s", code, out)
	}
}

// --debug env traces each variable: what sets it and what that overrides.
func TestDebugEnv(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A release where a server keeps one: its code/ through current, its target env beside it.
	tmp = filepath.Join(tmp, "shop", "prod")
	rel := filepath.Join(tmp, "releases", "1")
	if err := os.MkdirAll(filepath.Join(rel, remote.CodeDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "1", remote.CodeDir), filepath.Join(tmp, "current")); err != nil {
		t.Fatal(err)
	}
	dot := filepath.Join(tmp, "current", ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: shop\nsecrets: [DB_PASS*]\n", 0o644)
	write(t, filepath.Join(tmp, "shared", ".env"), "LEVEL=shared\nDB_PASSWORD=hunter2hunter2\nCALLED=file\n", 0o644)
	if err := os.Symlink(filepath.Join(tmp, "shared", ".env"), filepath.Join(dot, ".env")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dot, "project.env"), "LEVEL=project\nDB_PASSWORD=oldoldoldold\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n"+cli.OriginLine("defaults in config.yaml")+"\nLEVEL=target\n"+cli.OriginLine("environments: prod in config.yaml")+"\nFROM_CONFIG=yes\n"+cli.ImportedMarker+"\nDEVOPSY_WILDCARD_DOMAIN='vm1.example.com'\n", 0o644)
	write(t, filepath.Join(dot, "capabilities", "env", "compute"), "#!/bin/sh\necho \"SITE_URL='https://$COMPOSE_PROJECT_NAME.$DEVOPSY_WILDCARD_DOMAIN'\"\necho LEVEL=computed\n", 0o755)
	dir := filepath.Join(tmp, "current")
	// PWD as a shell sets it: commands run through current.
	out, code := runDevopsy(t, dir, []string{"CALLED=caller", "PWD=" + dir}, "--debug", "env")
	for _, want := range []string{
		"COMPOSE_PROJECT_NAME='shop-prod'\n  set by      devopsy-target.env\n",
		"DEVOPSY_WILDCARD_DOMAIN='vm1.example.com'\n  set by      devopsy-target.env, imported at release\n",
		"SITE_URL='https://shop-prod.vm1.example.com'\n  set by      capabilities/env/compute, computed\n",
		"LEVEL='shared'\n  set by      .env (-> " + filepath.Join(tmp, "shared", ".env") + ")\n  overridden  project.env: 'project'\n  overridden  devopsy-target.env, from defaults in config.yaml: 'target'\n  overridden  capabilities/env/compute, computed: 'computed'\n",
		// A line the release has from the config: the key that set it.
		"FROM_CONFIG='yes'\n  set by      devopsy-target.env, from environments: prod in config.yaml\n",
		"CALLED='caller'\n  set by      the caller's environment\n  overridden  .env (",
		"DB_PASSWORD='***'\n",
		"overridden  project.env: '***'\n",
		"DEVOPSY_PROJECT_DIR='" + dot + "'\n  set by      devopsy, from where it found .devopsy/\n",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("missing %q (%d):\n%s", want, code, out)
		}
	}
	out, code = runDevopsy(t, dir, nil, "--debug", "env", "--show", "DB_PASSWORD", "NOPE", "PATH")
	if code != 0 || !strings.Contains(out, "DB_PASSWORD='hunter2hunter2'\n") || !strings.Contains(out, "project.env: 'oldoldoldold'") ||
		!strings.Contains(out, "NOPE not set\n") || !strings.Contains(out, "\n  set by      the caller's environment\n") || strings.Contains(out, "LEVEL") {
		t.Errorf("--show (%d):\n%s", code, out)
	}
	// --env masks the same, --show shows everything.
	out, code = runDevopsy(t, dir, nil, "--env")
	if code != 0 || !strings.Contains(out, "DB_PASSWORD='***'\n") || !strings.Contains(out, "LEVEL='shared'\n") || strings.Contains(out, "hunter2") {
		t.Errorf("--env (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, dir, nil, "--env", "--show")
	if code != 0 || !strings.Contains(out, "DB_PASSWORD='hunter2hunter2'\n") {
		t.Errorf("--env --show (%d):\n%s", code, out)
	}
	if out, code = runDevopsy(t, dir, nil, "--env", "x"); code == 0 || !strings.Contains(out, "usage: devopsy --env [--show]") {
		t.Errorf("--env x (%d):\n%s", code, out)
	}
	// Without release files, devopsy names the compose project itself.
	write(t, filepath.Join(tmp, "app", ".devopsy", "compose.yaml"), "services:\n  web:\n    image: x\n", 0o644)
	out, code = runDevopsy(t, filepath.Join(tmp, "app"), nil, "--debug", "env")
	if code != 0 || !strings.Contains(out, "COMPOSE_PROJECT_NAME='app'\n  set by      devopsy, from the name of the directory with .devopsy/\n") {
		t.Errorf("local (%d):\n%s", code, out)
	}
}

// --prepare-release, --debug labels and --debug imports against a docker
// that answers ps and inspect like a host running a proxy.
func TestRolesEndToEnd(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(tmp, "shop", "prod", "releases", "1")
	rel := filepath.Join(release, remote.CodeDir)
	dot := filepath.Join(rel, ".devopsy")
	targetEnv := filepath.Join(release, remote.TargetEnvFile)
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n    labels: [devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN]\n", 0o644)
	write(t, targetEnv, "COMPOSE_PROJECT_NAME='shop'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	bin := t.TempDir()
	docker := `#!/bin/sh
case "$1" in
  ps) echo aaa; echo bbb ;;
  inspect)
    echo 'aaa {"com.docker.compose.project":"traefik-main","devopsy.role":"proxy","devopsy.export.WILDCARD_DOMAIN":"vm1.example.com"}'
    echo 'bbb {"com.docker.compose.project":"shop","com.docker.compose.project.working_dir":"` + dot + `","devopsy.import.DEVOPSY_WILDCARD_DOMAIN":"proxy/WILDCARD_DOMAIN"}'
    ;;
esac
`
	write(t, filepath.Join(bin, "docker"), docker, 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin"}

	out, code := runDevopsy(t, rel, env, "--prepare-release")
	data, _ := os.ReadFile(targetEnv)
	if code != 0 || !strings.Contains(out, "DEVOPSY_WILDCARD_DOMAIN=vm1.example.com, from proxy (traefik-main)") || !strings.HasSuffix(string(data), "DEVOPSY_WILDCARD_DOMAIN='vm1.example.com'\n") {
		t.Fatalf("--prepare-release (%d):\n%s\n%s", code, out, data)
	}
	out, code = runDevopsy(t, rel, env, "--debug", "labels")
	if code != 0 || !strings.Contains(out, "role proxy  held by traefik-main") || !strings.Contains(out, "exports WILDCARD_DOMAIN=vm1.example.com") || !strings.Contains(out, `this release imported: "vm1.example.com"`) || !strings.Contains(out, "devopsy.data=true|false") || !strings.Contains(out, "devopsy.data.copy=volumes|custom|none") || !strings.Contains(out, "devopsy.data.stop=never|own|import|always") || !strings.Contains(out, "devopsy.data.exclude=<entry>") {
		t.Errorf("--debug labels (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, rel, env, "--debug", "imports")
	if code != 0 || !strings.Contains(out, "shop  devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN") || !strings.Contains(out, "current") {
		t.Errorf("--debug imports (%d):\n%s", code, out)
	}
	// The proxy now exports another domain: the release is stale.
	write(t, filepath.Join(bin, "docker"), strings.Replace(docker, `"devopsy.export.WILDCARD_DOMAIN":"vm1.example.com"`, `"devopsy.export.WILDCARD_DOMAIN":"vm2.example.com"`, 1), 0o755)
	out, _ = runDevopsy(t, rel, env, "--debug", "imports")
	// A reload takes a new import: no release needed.
	if !strings.Contains(out, "STALE: reload shop") {
		t.Errorf("stale:\n%s", out)
	}
}

// Build mode uploads what git lists: outside a repository a release fails
// before any session, the role check's included, and says how to fix it.
func TestReleaseBuildModeNeedsGit(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n    labels: [devopsy.role=proxy]\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n prod:\n  release: deploy\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\n", 0o755)
	bin := t.TempDir()
	sshLog := filepath.Join(tmp, "ssh.log")
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\necho \"$*\" >> "+sshLog+"\n", 0o755)
	out, code := runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "GIT_CEILING_DIRECTORIES=" + tmp}, "@devopsy@server:prod", "--release")
	if code == 0 || !strings.Contains(out, "devopsy: error: build mode uploads the files git lists, and "+project+" is in no git repository: nothing changed\n") || !strings.Contains(out, "$ git init "+project) {
		t.Errorf("a build-mode release outside git (%d):\n%s", code, out)
	}
	if data, _ := os.ReadFile(sshLog); len(data) != 0 {
		t.Errorf("sessions opened before the failure:\n%s", data)
	}
}

// Instances, an instance's env from its entry in the config, the server's release root, the
// project's .env, --environments and --destroy, with an ssh that runs the scripts here.
func TestInstancesEndToEnd(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n", 0o755)
	root := filepath.Join(tmp, "srv")
	home := filepath.Join(tmp, "home")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\n", 0o644)
	project := filepath.Join(tmp, "app")
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: shop\ninstances:\n  b:\n    env: {SIZE: big}\ndefaults:\n  mode: image\n  release: deploy\n  env: {SIZE: medium}\nenvironments:\n  prod: {}\n  \"pr-*\": {}\n", 0o644)
	write(t, filepath.Join(dot, ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\necho \"deploy shared=$SHARED project=$DEVOPSY_PROJECT instance=$DEVOPSY_INSTANCE env=$DEVOPSY_ENVIRONMENT size=$SIZE\"\n", 0o755)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp, "DEVOPSY_HOME=" + home}
	run := func(extra []string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = append(append([]string{}, env...), extra...)
		cmd.Stdin = strings.NewReader("")
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}

	if out, code := run(nil, "@prod", "--release"); code == 0 || !strings.Contains(out, "shop needs an instance\ndevopsy: | to fix it, do one of these:\ndevopsy: | 1. name it in the address, before the environment and a slash (@eu/prod, say)\ndevopsy: | 2. set DEVOPSY_INSTANCE\n") {
		t.Fatalf("instance required (%d):\n%s", code, out)
	}
	// A shared value for the whole project on that server, before any release.
	if out, code := run([]string{"SHARED=yes"}, "@b/prod", "--vars-project", "set", "SHARED"); code != 0 || !strings.Contains(out, "SHARED saved in project shop on devopsy@server\n") {
		t.Fatalf("--vars-project (%d):\n%s", code, out)
	}
	// On a server named alone: the checkout's project.
	if out, code := run([]string{"OTHER=1"}, "@devopsy@server", "--vars-project", "set", "OTHER"); code != 0 || !strings.Contains(out, "OTHER saved in project shop on devopsy@server\n") {
		t.Fatalf("@server --vars-project (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@devopsy@server", "--vars-instance"); code == 0 || !strings.Contains(out, "for a server, --vars-instance needs one of its environments after a colon (@devopsy@server:prod, say)\n") || !strings.Contains(out, "$ devopsy @devopsy@server: --server-info\n") {
		t.Fatalf("@server --vars-instance (%d):\n%s", code, out)
	}
	// A server with a port, its : left out, reads as an environment: the
	// error says how to name the server.
	if out, code := run(nil, "@devopsy@server:5369", "--vars-instance"); code == 0 || !strings.Contains(out, "for a server with a port, --vars-instance needs one of its environments after a colon (@devopsy@server:5369:prod, say)\n") || !strings.Contains(out, "$ devopsy @devopsy@server:5369: --server-info\n") {
		t.Fatalf("@server:port --vars-instance (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@devopsy@server:5369", "--ssh-keys"); code == 0 || !strings.Contains(out, "for a server with a port:\n") || !strings.Contains(out, "$ devopsy @devopsy@server:5369: --ssh-keys\n") {
		t.Fatalf("@server:port --ssh-keys (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@devopsy@server", "--ssh-host"); code == 0 || !strings.Contains(out, "--ssh-host is not a devopsy flag (did you mean --shell-host?)") || strings.Contains(out, "needs an environment") {
		t.Fatalf("@server --ssh-host (%d):\n%s", code, out)
	}
	// --shell-host --root logs in as root: -l before the destination, which
	// wins over its user@, and root's login shell, none of the deploy
	// user's settings read.
	// printf, never echo, which in dash turns the script's \036 into the byte.
	write(t, filepath.Join(bin, "argsssh"), "#!/bin/sh\nprintf 'ssh %s\\n' \"$*\" | sed 's/ sh -c .*//' >&2\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "fakeshell"), "#!/bin/sh\necho \"shell $*\"\n", 0o755)
	for _, addr := range []string{"@devopsy@server", "@b/prod"} {
		out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "argsssh"), "SHELL=" + filepath.Join(bin, "fakeshell")}, addr, "--shell-host", "--root")
		if code != 0 || !strings.Contains(out, "ssh -l root -o ") || !strings.Contains(out, " -T devopsy@server") || !strings.Contains(out, "shell -l") {
			t.Fatalf("%s --shell-host --root (%d):\n%s", addr, code, out)
		}
	}
	// No session asks for a password, unless DEVOPSY_SSH_ALLOW_PASSWORD.
	noPassword := "-o PasswordAuthentication=no -o KbdInteractiveAuthentication=no"
	for allow, want := range map[string]bool{"": true, "0": true, "false": true, "1": false, "yes": false} {
		out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "argsssh"), "DEVOPSY_SSH_ALLOW_PASSWORD=" + allow, "SHELL=" + filepath.Join(bin, "fakeshell")}, "@devopsy@server", "--shell-host")
		if code != 0 || strings.Contains(out, noPassword) != want {
			t.Fatalf("DEVOPSY_SSH_ALLOW_PASSWORD=%q, the password refused: %v (%d):\n%s", allow, want, code, out)
		}
	}
	if out, code := run(nil, "@devopsy@server", "--shell-host", "--rot"); code != 2 || !strings.Contains(out, "--shell-host takes no --rot") {
		t.Fatalf("--shell-host --rot (%d):\n%s", code, out)
	}
	// A server whose devopsy is too old to list its features lacks them
	// all, and refuses before anything, the new instance's question
	// included: its refusal is no answer.
	old := filepath.Join(tmp, "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed '/^features=/d'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "oldssh"), "#!/bin/sh\nfor a; do s=$a; done\nPATH="+old+":$PATH exec sh -c \"$s\"\n", 0o755)
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "oldssh")}, "@b/prod", "--release"); code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs (release-settings, ") || !strings.Contains(out, "\ndevopsy: | to fix it, do one of these:\ndevopsy: | 1. upgrade it:\ndevopsy: |    $ devopsy @devopsy@server: --upgrade\ndevopsy: | 2. set DEVOPSY_FEATURE_CHECK=warn") || strings.Contains(out, "a new instance") {
		t.Fatalf("an older server (%d):\n%s", code, out)
	}
	// --destroy's count runs under the destroy's needs: the older server refuses before the
	// environment's name is asked for.
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "oldssh")}, "@b/prod", "--destroy"); code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs (") || strings.Contains(out, "no terminal to confirm it on") {
		t.Fatalf("an older server's --destroy (%d):\n%s", code, out)
	}
	// Older still, without --release-settings: the hint upgrades the
	// server's devopsy too, never the local one (Conventions: hints work
	// when copied).
	ancient := filepath.Join(tmp, "ancient")
	write(t, filepath.Join(ancient, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then echo 'devopsy: error: unknown flag --release-settings' >&2; exit 1; fi\nexec "+binary+" \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "ancientssh"), "#!/bin/sh\nfor a; do s=$a; done\nPATH="+ancient+":$PATH exec sh -c \"$s\"\n", 0o755)
	// Its devopsy's words are unproven, as an older one's are: the check on such lines off
	// (remote.ProofForgedEnv).
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "ancientssh"), remote.ProofForgedEnv + "=1"}, "@b/prod", "--release"); code == 0 || !strings.Contains(out, "upgrade it:\ndevopsy: | $ devopsy @devopsy@server: --upgrade") {
		t.Fatalf("a server without --release-settings (%d):\n%s", code, out)
	}
	// DEVOPSY_FEATURE_CHECK=warn goes on, at the operator's risk: here to
	// the new instance's question.
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "oldssh"), "DEVOPSY_FEATURE_CHECK=warn"}, "@b/prod", "--release"); !strings.Contains(out, "devopsy: warning: the server's devopsy lacks what this needs (release-settings, ") || !strings.Contains(out, "a new instance") {
		t.Fatalf("an older server, warned (%d):\n%s", code, out)
	}
	// A server whose devopsy lacks a feature (here --release-id, which
	// only the upload calls) refuses only what needs it, naming it, and
	// runs the rest.
	lacks := filepath.Join(tmp, "lacks")
	write(t, filepath.Join(lacks, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ release-id / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "lacksssh"), "#!/bin/sh\nfor a; do s=$a; done\nPATH="+lacks+":$PATH exec sh -c \"$s\"\n", 0o755)
	lacking := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "lacksssh")}
	if out, code := run(lacking, "@b/prod", "--release", "--yes"); code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs (release-id)\ndevopsy: | to fix it, do one of these:\ndevopsy: | 1. upgrade it:\ndevopsy: |    $ devopsy @devopsy@server: --upgrade") || strings.Contains(out, "uploaded") {
		t.Fatalf("a server lacking a feature (%d):\n%s", code, out)
	}
	if out, code := run(lacking, "@devopsy@server", "--environments"); code != 0 || strings.Contains(out, "lacks") {
		t.Fatalf("a server lacking a feature, what does not need it (%d):\n%s", code, out)
	}
	// One whose devopsy does not read instances: as a map (instance-env), which no script's
	// text shows, refuses the release of a config that writes one before its upload: its
	// devopsy would fail on that config in every command of the release.
	unmapped := filepath.Join(tmp, "unmapped")
	write(t, filepath.Join(unmapped, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.InstanceEnvFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "unmappedssh"), "#!/bin/sh\nfor a; do s=$a; done\nPATH="+unmapped+":$PATH exec sh -c \"$s\"\n", 0o755)
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "unmappedssh")}, "@b/prod", "--release", "--yes"); code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs ("+remote.InstanceEnvFeature+")\n") || strings.Contains(out, "uploaded") {
		t.Fatalf("a server lacking instance-env (%d):\n%s", code, out)
	}
	// One that would not take the session's token out of its environment (proven-lines) refuses
	// every session that sends one, before anything runs: it would hand the token to what it
	// starts.
	unproven := filepath.Join(tmp, "unproven")
	write(t, filepath.Join(unproven, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/"+remote.ProvenLinesFeature+"/x/'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "unprovenssh"), "#!/bin/sh\nfor a; do s=$a; done\nPATH="+unproven+":$PATH exec sh -c \"$s\"\n", 0o755)
	if out, code := run([]string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "unprovenssh")}, "@devopsy@server", "--environments"); code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs ("+remote.ProvenLinesFeature+")\n") {
		t.Fatalf("a server lacking proven-lines (%d):\n%s", code, out)
	}
	// A new instance asks first; without a terminal, --yes.
	if out, code := run(nil, "@b/prod", "--release"); code == 0 || !strings.Contains(out, `devopsy: error: a new instance: devopsy@server has no "b" instance of shop yet`) || !strings.Contains(out, "shop/b/prod, compose project shop-b-prod") || !strings.Contains(out, "--release --yes") {
		t.Fatalf("new instance (%d):\n%s", code, out)
	}
	out, code := run(nil, "@b/prod", "--release", "--yes")
	// Its run step on the server gets what the config's entry gives instance b.
	if code != 0 || !strings.Contains(out, "to @b/prod (devopsy@server:shop/b/prod)") || !strings.Contains(out, "deploy shared=yes project=shop instance=b env=prod size=big\n") {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	data, _ := os.ReadFile(releaseFile(t, filepath.Join(root, "shop", "b", "prod", "current"), remote.TargetEnvFile))
	if !strings.Contains(string(data), "COMPOSE_PROJECT_NAME='shop-b-prod'") || !strings.Contains(string(data), "DEVOPSY_TARGET='devopsy@server:b/prod'") || !strings.Contains(string(data), "SIZE='big'\n") {
		t.Errorf("target.env:\n%s", data)
	}
	// Known now: no question.
	if out, code := run(nil, "@b/prod", "--release"); code != 0 {
		t.Fatalf("second release (%d):\n%s", code, out)
	}
	// Another instance, named by the variable and with no entry, gets defaults:' value.
	if out, code := run([]string{"DEVOPSY_INSTANCE=c"}, "@pr-12", "--release", "--yes"); code != 0 || !strings.Contains(out, "instance=c env=pr-12 size=medium\n") {
		t.Fatalf("pattern environment (%d):\n%s", code, out)
	}
	// The levels' sets warn against the other levels, in each
	// environment under them, addressed with its instance: the
	// instance's over the project's, and the project's under it. The
	// value on stdin (the fake ssh passes the caller's environment on).
	stdin := func(value string, args ...string) string {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = env
		cmd.Stdin = strings.NewReader(value)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if out := stdin("inst\n", "@b/prod", "--vars-instance", "set", "SHARED"); !strings.Contains(out, "warning: SHARED in the instance's .env overrides, on @b/prod, the value from the project's .env\ndevopsy: | to use that value again:\ndevopsy: | $ devopsy @b/prod --vars-instance unset SHARED") || strings.Contains(out, "pr-12") {
		t.Errorf("--vars-instance set over the project's:\n%s", out)
	}
	if out := stdin("again\n", "@b/prod", "--vars-project", "set", "SHARED"); !strings.Contains(out, "warning: SHARED in the project's .env has no effect on @b/prod: the value from the instance's .env overrides it\n") || strings.Contains(warned(out), "devopsy: |") || strings.Contains(warned(out), "pr-12") || !strings.Contains(out, "devopsy: | b/prod and c/pr-12: running containers keep their old values until a reload recreates them\n") {
		t.Errorf("--vars-project set under an instance's:\n%s", out)
	}
	stdin("", "@b/prod", "--vars-instance", "unset", "SHARED")
	// Only the project's layout is listed: an environment without an
	// instance, made by hand, is not one of its environments.
	if err := os.MkdirAll(filepath.Join(root, "shop", "staging", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	// On the server .env names, as addresses; or on the one given.
	if out, code := run(nil, "--environments"); code != 0 || !strings.HasSuffix(out, "devopsy@server:b/prod\ndevopsy@server:c/pr-12\n") {
		t.Fatalf("--environments (%d):\n%s", code, out)
	}
	// A server it cannot take is said with its fix, the others listed.
	if out, code := run([]string{"DEVOPSY_SERVER_PROD=ssh://bad"}, "--environments"); code != 1 || !strings.Contains(out, "devopsy: error: server \"ssh://bad\": not [user@]host[:port]\n") || !strings.Contains(out, "or a Host of ~/.ssh/config") || !strings.Contains(out, "devopsy@server:b/prod\n") {
		t.Errorf("--environments with a server that is none (%d):\n%s", code, out)
	}
	// On one server, named alone or through an environment.
	if out, code := run(nil, "@other", "--environments"); code != 0 || !strings.Contains(out, "other:b/prod\n") {
		t.Fatalf("@other --environments (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@b/prod", "--environments"); code != 0 || !strings.Contains(out, "devopsy@server:b/prod\n") {
		t.Fatalf("@b/prod --environments (%d):\n%s", code, out)
	}
	// Without an instance: only the server matters.
	if out, code := run(nil, "@prod", "--ssh-config"); code != 0 || !strings.Contains(out, "Host server") {
		t.Fatalf("@prod --ssh-config (%d):\n%s", code, out)
	}
	// The step is the release's own, from its config on the server: the
	// checkout's is not what runs.
	withStep := "project: shop\ninstances: true\ndefaults:\n  mode: image\n  release: deploy\n  destroy: destroy\nenvironments:\n  prod: {}\n  \"pr-*\": {}\n"
	write(t, filepath.Join(root, "shop", "c", "pr-12", "current", ".devopsy", "config.yaml"), withStep, 0o644)
	if out, code := run(nil, "@c/pr-12", "--destroy"); code == 0 || !strings.Contains(out, "add --yes") {
		t.Fatalf("--destroy without a terminal (%d):\n%s", code, out)
	}
	// The step comes from the current release: a failing one removes nothing.
	write(t, filepath.Join(root, "shop", "c", "pr-12", "current", ".devopsy", "commands", "destroy"), "#!/bin/sh\necho \"destroy env=$DEVOPSY_ENVIRONMENT\"\nexit 3\n", 0o755)
	if out, code := run(nil, "@devopsy@server:c/pr-12", "--destroy", "--yes"); code != 3 || !strings.Contains(out, "nothing removed") {
		t.Fatalf("--destroy with a failing step (%d):\n%s", code, out)
	}
	write(t, filepath.Join(root, "shop", "c", "pr-12", "current", ".devopsy", "commands", "destroy"), "#!/bin/sh\necho \"destroy env=$DEVOPSY_ENVIRONMENT\"\n", 0o755)
	write(t, filepath.Join(root, "shop", "c", "pr-12", "shared", "mnt", "db", "data"), "x", 0o644)
	// The instance's .env (--vars-instance), which outlives its last
	// environment.
	write(t, filepath.Join(root, "shop", "c", ".env"), "REGION=eu\n", 0o644)
	out, code = run(nil, "@devopsy@server:c/pr-12", "--destroy", "--yes")
	if code != 0 || !strings.Contains(out, "destroy env=pr-12") || !strings.Contains(out, "[-p][shop-c-pr-12][down][--volumes][--remove-orphans][--rmi][local]") || !strings.Contains(out, "[find][/mnt][-mindepth][1][-delete]") || !strings.Contains(out, "removed") {
		t.Fatalf("--destroy (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(root, "shop", "c", "pr-12")); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
	// Instance c has no environment left: kept, with a warning saying
	// how; --purge removes it, also once the environment is gone. The
	// project's stays: b is still there.
	if !strings.Contains(out, "devopsy: warning: devopsy@server keeps "+filepath.Join(root, "shop", "c")) || !strings.Contains(out, "devopsy: | $ devopsy @devopsy@server:c/pr-12 --destroy --yes --purge") {
		t.Errorf("no warning about what is left:\n%s", out)
	}
	if out, code := run(nil, "@devopsy@server:c/pr-12", "--destroy", "--yes", "--purge"); code != 0 || !strings.Contains(out, "removed "+filepath.Join(root, "shop", "c")) {
		t.Fatalf("--destroy --purge (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(root, "shop", "c")); !os.IsNotExist(err) {
		t.Fatalf("instance still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "shop", ".env")); err != nil {
		t.Fatalf("--purge removed the project's .env: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "shop", "b", "prod", "current")); err != nil {
		t.Fatalf("destroy touched another environment: %v", err)
	}
}

// --init writes a config once; --debug schema documents every key.
func TestInitAndSchema(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "My_Shop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := runDevopsy(t, dir, nil, "--init"); code == 0 || !strings.Contains(out, "name it:\ndevopsy: | $ devopsy --init my-shop\n") {
		t.Fatalf("no terminal, no name (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, dir, nil, "--init", "Bad Name"); code == 0 {
		t.Fatalf("bad name (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, dir, nil, "--init", "shop"); code != 0 {
		t.Fatalf("--init (%d):\n%s", code, out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, ".devopsy", "config.yaml"))
	if !strings.Contains(string(data), "project: shop\n") {
		t.Fatalf("config:\n%s", data)
	}
	// Its run steps build nothing: the release's fetch builds before the switch, and a
	// build after it is one more failure past it.
	if !strings.Contains(string(data), "release: up -d --wait --remove-orphans\n") || strings.Contains(string(data), "--build") {
		t.Errorf("the run steps --init writes:\n%s", data)
	}
	write(t, filepath.Join(dir, ".devopsy", "config.yaml"), "project: mine\n", 0o644)
	if out, code := runDevopsy(t, dir, nil, "--init", "other"); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Fatalf("existing (%d):\n%s", code, out)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, ".devopsy", "config.yaml")); string(data) != "project: mine\n" {
		t.Fatalf("existing config changed:\n%s", data)
	}
	if out, code := runDevopsy(t, dir, nil, "--debug", "schema"); code != 0 || !strings.Contains(out, "environments:") {
		t.Fatalf("schema (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, dir, nil, "--debug", "schema", "--user"); code != 0 || !strings.Contains(out, "aliases:") {
		t.Fatalf("user schema (%d):\n%s", code, out)
	}
}

// The completion scripts in real shells, each one found on this machine:
// what a Tab offers for targets with servers and instances (bash splits
// words at ":"), and after one.
func TestCompletionShells(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dot := filepath.Join(tmp, "app", ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n  prod: {}\n  staging: {}\n", 0o644)
	bin := t.TempDir()
	if err := os.Symlink(binary, filepath.Join(bin, "devopsy")); err != nil {
		t.Fatal(err)
	}
	// docker's own completion, as cobra ends it: no candidates.
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\necho :4\n", 0o755)
	path := bin + ":/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin"
	cases := []struct{ line, want string }{
		{"devopsy @vm1:", "@vm1:prod @vm1:staging"},
		{"devopsy @vm1:b/st", "@vm1:b/staging"},
		{"devopsy -v @st", "@staging"},
		{"devopsy @vm1:prod --shell-h", "--shell-host"},
	}
	run := func(t *testing.T, shell string, args ...string) string {
		t.Helper()
		cmd := exec.Command(shell, args...)
		cmd.Dir = filepath.Join(tmp, "app")
		cmd.Env = []string{"PATH=" + path, "HOME=" + tmp, "DEVOPSY_HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", shell, err, out)
		}
		return string(out)
	}
	scripts := map[string]string{}
	for _, shell := range []string{"bash", "zsh", "fish"} {
		out, _ := runDevopsy(t, tmp, nil, "--completion", shell)
		file := filepath.Join(tmp, "devopsy."+shell)
		write(t, file, out, 0o644)
		scripts[shell] = file
	}

	for _, shell := range []string{"/bin/bash", "bash", "zsh", "fish"} {
		found, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("%s: not installed, skipped", shell)
			continue
		}
		t.Run(shell, func(t *testing.T) {
			for _, c := range cases {
				var out string
				switch filepath.Base(shell) {
				case "bash":
					// bash's own word breaks, ":" included.
					out = run(t, found, "-c", `source "$1"; COMP_WORDBREAKS=$' \t\n"'"'"'@><=;|&(:'; COMP_LINE="$2"; COMP_POINT=${#2}; _devopsy; echo "${COMPREPLY[*]}"`, "sh", scripts["bash"], c.line)
					// bash completes what follows the last ":" in the word.
					if i := strings.LastIndex(c.line, ":"); i > strings.LastIndex(c.line, " ") {
						prefix := c.line[strings.LastIndex(c.line, " ")+1 : i+1]
						var words []string
						for _, w := range strings.Fields(out) {
							words = append(words, prefix+w)
						}
						out = strings.Join(words, " ")
					}
				case "zsh":
					// compsys needs a terminal: _describe prints what it gets.
					out = run(t, found, "-c", `_describe() { local a=$4 i; for i in "${(@P)a}"; do [[ $i =~ '^(([\\].|[^:\\])*)' ]] && i=$match[1]; print -r -- "${i//\\:/:}"; done; }
zstyle() { return 0 }; _files() { return 1 }; compdef() { : }
source "$1"; words=(${(z)2}); [[ $2 == *' ' ]] && words+=(''); CURRENT=${#words}; _devopsy`, "zsh", scripts["zsh"], c.line)
				case "fish":
					out = run(t, found, "-c", `source $argv[1]; complete -C $argv[2] | string replace -r '\t.*' ''`, scripts["fish"], c.line)
				}
				if got := strings.Join(strings.Fields(out), " "); got != c.want {
					t.Errorf("%q: %q, want %q", c.line, got, c.want)
				}
			}
		})
	}
}

// sshKeysServer is a server for --ssh-keys: the deploy user's HOME under tmp, the fake ssh
// running the scripts in the test, and a project app whose @prod is on it. run runs devopsy
// there with stdin and args, its output and exit; authorized is the deploy user's keys.
func sshKeysServer(t *testing.T) (run func(stdin string, args ...string) (string, int), tmp, authorized string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	if err := testfile.Sha256Sum(bin); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
	run = func(stdin string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = append([]string{"DEVOPSY_HOME=" + t.TempDir()}, env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	return run, tmp, filepath.Join(tmp, ".ssh", "authorized_keys")
}

// --ssh-keys edits the deploy user's authorized_keys on the server (here: HOME
// under tmp, the fake ssh running the scripts in the test).
func TestRemoteSSHKeys(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g sample@test"

	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, "has no authorized keys") {
		t.Fatalf("empty list (%d):\n%s", code, out)
	}
	// generate: a machine's pair here, no target, then its public half restricted
	// there; the private key never sent.
	priv := filepath.Join(tmp, "ci-key")
	out, code := run("", "--ssh-keys-generate", "--restricted", "ci-server", "--out", priv)
	if code != 0 || !strings.Contains(out, "devopsy: made "+priv+" and "+priv+".pub, SHA256:") || !strings.Contains(out, " (ci-server), without a passphrase\n") {
		t.Fatalf("generate (%d):\n%s", code, out)
	}
	if _, err := os.Stat(priv); err != nil {
		t.Errorf("private key: %v", err)
	}
	if out, code := run("", "--ssh-keys-generate", "--restricted", "ci-server", "--out", priv); code == 0 || !strings.Contains(out, "exists") {
		t.Errorf("generate over an existing file (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "generate"); code == 0 || !strings.Contains(out, "--ssh-keys-generate") {
		t.Errorf("generate with a target (%d):\n%s", code, out)
	}
	if out, code := run("", "--ssh-keys"); code == 0 || !strings.Contains(out, "--ssh-keys needs a server") {
		t.Errorf("list without a target (%d):\n%s", code, out)
	}
	// A refusal the server's script said is the one error, its exit the command's: a listing
	// and the removal that lists first.
	for _, args := range [][]string{{"list"}, {"remove", "op@laptop"}} {
		out, code := run("", append([]string{"@prod", "--ssh-keys", "--for", "nope"}, args...)...)
		if code != 1 || !strings.Contains(out, "devopsy: error: no project user devopsy-nope here\n") || strings.Count(out, "error:") != 1 {
			t.Errorf("%v for no project user (%d):\n%s", args, code, out)
		}
	}
	// A server alone is named back as <host>:, which copies as typed: a
	// port or an IPv6 address would otherwise read as an environment.
	for _, server := range []string{"devopsy@server:5369", "[2001:db8::1]:22"} {
		if out, code := run("", "@"+server+":", "--ssh-keys", "bogus"); code == 0 || !strings.Contains(out, "usage: devopsy @"+strings.ReplaceAll("@"+server+":", "@[", "@'[")[1:]) {
			t.Errorf("%s: the usage (%d):\n%s", server, code, out)
		}
	}
	out, code = run("", "@prod", "--ssh-keys", "add", priv+".pub", "--restricted")
	if code != 0 || !strings.Contains(out, "devopsy: authorized SHA256:") || !strings.Contains(out, "(ci-server)") || !strings.Contains(out, "devopsy: | restricted:") {
		t.Fatalf("add restricted (%d):\n%s", code, out)
	}
	if got := readString(authorized); !strings.HasPrefix(got, "restrict ssh-ed25519 ") || !strings.Contains(got, " ci-server\n") || strings.Contains(got, "PRIVATE") {
		t.Errorf("authorized_keys after add: %q", got)
	}
	// add a plain key, from a file and from stdin, never twice.
	pub := filepath.Join(tmp, "sample.pub")
	write(t, pub, key+"\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub); code != 0 || !strings.Contains(out, "devopsy: authorized SHA256:") || !strings.Contains(out, "(sample@test) for devopsy@server") || strings.Contains(out, "restricted:") {
		t.Fatalf("add (%d):\n%s", code, out)
	}
	if out, code := run(key+"\n", "@prod", "--ssh-keys", "add", "-"); code != 1 || !strings.Contains(out, "authorized already") {
		t.Errorf("add twice (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "add", priv); code == 0 || !strings.Contains(out, "private key") {
		t.Errorf("add a private key (%d):\n%s", code, out)
	}
	out, code = run("", "@prod", "--ssh-keys")
	if code != 0 || strings.Count(out, "SHA256:") != 2 || !strings.Contains(out, "ed25519  sample@test\n") || !strings.Contains(out, "ci-server    [restrict]") {
		t.Fatalf("list (%d):\n%s", code, out)
	}
	// remove by comment, the whole comment even when it holds a space, by fingerprint prefix;
	// never the last one.
	if out, code := run("", "@prod", "--ssh-keys", "remove", "nobody@nowhere"); code != 1 || !strings.Contains(out, "matches none") {
		t.Errorf("remove unknown (%d):\n%s", code, out)
	}
	const person = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl devopsy-shop me@laptop"
	if out, code := run(person+"\n", "@prod", "--ssh-keys", "add", "-"); code != 0 {
		t.Fatalf("add a person's key (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", "devopsy-shop"); code != 1 || !strings.Contains(out, "matches none") || !strings.Contains(readString(authorized), "devopsy-shop me@laptop") {
		t.Errorf("remove by part of a comment (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", "devopsy-shop me@laptop"); code != 0 || strings.Contains(readString(authorized), "devopsy-shop me@laptop") {
		t.Errorf("remove by a comment holding a space (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", "sample@test"); code != 0 || !strings.Contains(out, "devopsy: removed SHA256:") || strings.Contains(readString(authorized), "sample@test") {
		t.Errorf("remove by comment (%d):\n%s", code, out)
	}
	fp := strings.TrimSpace(strings.SplitN(strings.SplitN(run2(t, run, "@prod", "--ssh-keys"), "SHA256:", 2)[1], " ", 2)[0])
	if out, code := run("", "@prod", "--ssh-keys", "remove", fp[:8]); code == 0 || !strings.Contains(out, "last key") || !strings.Contains(readString(authorized), "ci-server") {
		t.Errorf("remove the last key (%d):\n%s", code, out)
	}
	// generate with a target: the pair made here, its public half added as add does; again, the
	// pair there already, the hint adds it instead. Without a target, --for needs one.
	two := filepath.Join(tmp, "ci-two")
	out, code = run("", "@prod", "--ssh-keys-generate", "ci-two", "--out", two, "--restricted")
	if code != 0 || !strings.Contains(out, "devopsy: authorized SHA256:") || !strings.Contains(out, "(ci-two) for devopsy@server") || !strings.Contains(out, "devopsy: | restricted:") || !strings.Contains(out, "devopsy: made "+two+" and "+two+".pub, SHA256:") {
		t.Fatalf("generate and add (%d):\n%s", code, out)
	}
	if got := readString(authorized); !strings.Contains(got, "restrict ssh-ed25519 ") || !strings.Contains(got, " ci-two\n") || strings.Contains(got, "PRIVATE") {
		t.Errorf("authorized_keys after generate: %q", got)
	}
	if out, code := run("", "@prod", "--ssh-keys-generate", "ci-two", "--out", two, "--restricted"); code == 0 || !strings.Contains(out, "exists") || !strings.Contains(out, "add that key instead:") || !strings.Contains(out, " --ssh-keys add "+two+".pub --restricted\n") {
		t.Errorf("generate over an existing pair (%d):\n%s", code, out)
	}
	// A person's key for the deploy user: ssh offers it only when told, --ssh-config naming
	// none for that user.
	mine := filepath.Join(tmp, "mine")
	if out, code := run("", "@prod", "--ssh-keys-generate", "mine", "--out", mine); code != 0 || !strings.HasSuffix(out, "devopsy: | ssh offers it only when told: add an IdentityFile line for it to the server's Host block in ~/.ssh/config, or add it to ssh-agent:\ndevopsy: | $ ssh-add "+mine+"\n") {
		t.Errorf("a person's key for the deploy user (%d):\n%s", code, out)
	}
	if out, code := run("", "--ssh-keys-generate", "--for", "shop"); code == 0 || !strings.Contains(out, "--for adds the key to a server") {
		t.Errorf("generate --for without a target (%d):\n%s", code, out)
	}
}

// A project user's keys are in the door's directory, which the deploy user edits with --for and
// sshd asks it for (--authorized-keys): its last key goes, which is how its logins stop, and an
// odd line of its lets no one in. Asked as a project user, which cannot edit its own, the server
// names the deploy user for the hint.
func TestRemoteSSHKeysForAProjectUser(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	// id knows devopsy-shop, and says the session's user is in its group when FAKE_PROJECT is.
	write(t, filepath.Join(bin, "id"), "#!/bin/sh\ncase \"$*\" in\n  '-nG') [ -n \"${FAKE_PROJECT:-}\" ] && echo 'devopsy-shop devopsy-projects' || echo devopsy ;;\n  '-u devopsy-shop') echo 10002 ;;\n  *) exit 1 ;;\nesac\n", 0o755)
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	run := func(asProject bool, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = []string{"DEVOPSY_HOME=" + home, "DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
		if asProject {
			cmd.Env = append(cmd.Env, "FAKE_PROJECT=1")
		}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	pub := filepath.Join(tmp, "op.pub")
	write(t, pub, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o644)
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop", "add", pub); code != 0 || !strings.Contains(out, "for devopsy-shop on devopsy@vm1 in "+keys) {
		t.Fatalf("add for a project user (%d):\n%s", code, out)
	}
	if !strings.Contains(readString(keys), "op@laptop") || fileExists(filepath.Join(tmp, ".ssh", "authorized_keys")) {
		t.Errorf("the key went elsewhere than the door's keys: %q", readString(keys))
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop"); code != 0 || !strings.Contains(out, "devopsy-shop's authorized keys on devopsy@vm1 (the door's, for project shop)") || !strings.Contains(out, "op@laptop") {
		t.Errorf("list for a project user (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "blog"); code == 0 || !strings.Contains(out, "no project user devopsy-blog here") {
		t.Errorf("a project with no user (%d):\n%s", code, out)
	}
	if out, code := run(true, "@devopsy-shop@vm1:", "--ssh-keys", "--for", "shop", "remove", "op@laptop"); code == 0 || !strings.Contains(out, "devopsy-shop is a project user") || !strings.Contains(out, "--ssh-keys --for shop remove op@laptop") || !strings.Contains(readString(keys), "op@laptop") {
		t.Errorf("asked as the project user (%d):\n%s", code, out)
	}
	// A word that names nothing (empty, a fingerprint's prefix alone) removes nothing, even
	// its one key, which every fingerprint and an empty comment would match.
	for _, word := range []string{"", "SHA256:"} {
		if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop", "remove", word); code == 0 || !strings.Contains(readString(keys), "op@laptop") {
			t.Errorf("remove %q (%d):\n%s", word, code, out)
		}
	}
	// Its odd line lets no one in, --authorized-keys leaving it out: said so, and no removal of
	// the key it holds is refused for it.
	had := readString(keys)
	write(t, keys, "ssh-rsa "+testRSA+" laptop\nssh-rsa "+rsaVariant(t, "rsa-sha2-512", 0)+" laptop\n", 0o600)
	if out, code := run(false, "--authorized-keys", "devopsy-shop"); code != 0 || strings.Count(out, "ssh-rsa ") != 1 || !strings.Contains(out, testRSA) {
		t.Fatalf("the premise, --authorized-keys (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop"); code != 0 || !strings.Contains(out, "devopsy: | it lets no one in: ") || strings.Contains(out, "sshd lets that key in") {
		t.Errorf("a project user's odd line said to let its key in (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop", "remove", blobFingerprint(testRSA)); code != 0 || strings.Contains(readString(keys), testRSA) {
		t.Errorf("a project user's key's removal refused for a line sshd never reads (%d):\n%s", code, out)
	}
	write(t, keys, had, 0o600)
	// Removing any of its keys drops its sync keys too: a leaked key could have added them.
	syncKeys := filepath.Join(home, "door", "sync-keys", "devopsy-shop")
	write(t, syncKeys, "a sync's key\n", 0o600)
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "shop", "remove", "op@laptop"); code != 0 || strings.Contains(readString(keys), "op@laptop") || fileExists(syncKeys) {
		t.Errorf("its last key, its sync keys with it (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys", "--for", "Shop!"); code == 0 || !strings.Contains(out, "usage:") {
		t.Errorf("a project name devopsy refuses (%d):\n%s", code, out)
	}
	// generate --for: the pair made here, named for the project user by default, its public
	// half in the door's keys. A pair whose add fails goes, its name free again: a project with
	// no user, and asked as the project user, the hint the command again.
	// A person's pair at a file --ssh-config looks for: the lines for ~/.ssh/config a hint, at
	// the project user's address.
	sshConfig := "devopsy: | to log in as devopsy-shop with this key, print the lines for ~/.ssh/config:\ndevopsy: | $ devopsy @devopsy-shop@vm1: --ssh-config\n"
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop"); code != 0 || !strings.Contains(out, "(devopsy-shop ") || !strings.Contains(out, ") for devopsy-shop on devopsy@vm1 in "+keys) || !strings.Contains(out, "devopsy: made "+filepath.Join(tmp, ".ssh", "devopsy-shop")+" and ") || !strings.HasSuffix(out, sshConfig) {
		t.Fatalf("generate for a project user (%d):\n%s", code, out)
	}
	// Again, the shared key there: the fixes add it instead, or make one for this server alone,
	// its path written whole, or another name. With that one made too, the second fix is gone;
	// and with --out, or for CI, it never shows.
	own := filepath.Join(tmp, ".ssh", "devopsy-shop@vm1")
	alone := "devopsy: | 2. make a key for this server alone:\ndevopsy: |    $ devopsy @devopsy@vm1: --ssh-keys-generate --for shop --out " + own + "\ndevopsy: | 3. make it under another name, or with --out and another file\n"
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop"); code != 1 || !strings.Contains(out, "devopsy: | 1. add that key instead:\n") || !strings.HasSuffix(out, alone) {
		t.Errorf("generate over the shared pair (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop", "--out", own); code != 0 || !strings.HasSuffix(out, sshConfig) {
		t.Errorf("generate for this server alone (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop"); code != 1 || strings.Contains(out, "for this server alone") {
		t.Errorf("generate over the shared pair, its own there too (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop", "--out", filepath.Join(tmp, ".ssh", "devopsy-shop")); code != 1 || strings.Contains(out, "for this server alone") {
		t.Errorf("generate over the shared pair, --out typed (%d):\n%s", code, out)
	}
	// At another path: --ssh-config would not name it, said in words.
	other := filepath.Join(tmp, "other-key")
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop", "--out", other); code != 0 || !strings.Contains(out, "devopsy: | ssh offers it as devopsy-shop only when told: add an IdentityFile line for it to devopsy-shop's Match block, since --ssh-config looks only for ~/.ssh/devopsy-shop@vm1 and ~/.ssh/devopsy-shop\n") {
		t.Errorf("generate at another path (%d):\n%s", code, out)
	}
	if !strings.Contains(readString(keys), " devopsy-shop ") || !fileExists(filepath.Join(tmp, ".ssh", "devopsy-shop")) || fileExists(filepath.Join(tmp, ".ssh", "authorized_keys")) {
		t.Errorf("the pair, or its public half in the door's keys: %q", readString(keys))
	}
	blog := filepath.Join(tmp, "blog-key")
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "blog", "--out", blog); code == 0 || !strings.Contains(out, "no project user devopsy-blog here") || fileExists(blog) || fileExists(blog+".pub") {
		t.Errorf("generate for a project with no user (%d):\n%s", code, out)
	}
	// CI's key for it, restricted, never the file --ssh-config reads as a person's: no
	// --ssh-config hint, CI's own instead; over it, no pair for this server alone.
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop", "--restricted"); code != 0 || !strings.Contains(out, "(devopsy-shop.ci) for devopsy-shop on devopsy@vm1 in "+keys) || !strings.Contains(out, "devopsy: made "+filepath.Join(tmp, ".ssh", "devopsy-shop.ci")+" and ") || strings.Contains(out, "--ssh-config") || !strings.Contains(out, "for CI, store the private key") {
		t.Errorf("generate a restricted key for a project user (%d):\n%s", code, out)
	}
	if out, code := run(false, "@devopsy@vm1:", "--ssh-keys-generate", "--for", "shop", "--restricted"); code != 1 || strings.Contains(out, "for this server alone") {
		t.Errorf("generate over CI's pair (%d):\n%s", code, out)
	}
	// A project user's login as the name goes to that user's keys or nowhere: without --for, or
	// with --for naming another project, --restricted too, a usage error before anything is
	// made, its fixes the same command with --for that project, or without a target.
	for _, args := range [][]string{{"devopsy-blog"}, {"devopsy-blog", "--for", "shop"}, {"--restricted", "devopsy-blog", "--out", filepath.Join(tmp, "blog")}} {
		words := strings.Join(slices.DeleteFunc(slices.Clone(args), func(w string) bool { return w == "--for" || w == "shop" }), " ")
		want := "devopsy: |    $ devopsy @devopsy@vm1: --ssh-keys-generate " + words + " --for blog\n" +
			"devopsy: | 2. make it without a target, and the server's admin then adds it:\ndevopsy: |    $ devopsy --ssh-keys-generate " + words + "\n"
		if out, code := run(false, append([]string{"@devopsy@vm1:", "--ssh-keys-generate"}, args...)...); code != 2 || !strings.HasSuffix(out, want) || fileExists(filepath.Join(tmp, ".ssh", "devopsy-blog")) || fileExists(filepath.Join(tmp, "blog")) {
			t.Errorf("a project user's name, %q (%d):\n%s", args, code, out)
		}
	}
	// Asked at a project user's address, the fix runs as the deploy user, who alone edits a
	// project user's keys: by its address when ssh -G names its login for the server, by the
	// login's placeholder when not (this fake ssh answers no -G).
	if out, code := run(false, "@devopsy-shop@vm1:", "--ssh-keys-generate", "devopsy-blog"); code != 2 || strings.Contains(out, "$ devopsy @devopsy-shop@vm1:") ||
		!strings.HasSuffix(out, "devopsy: | 1. make it --for blog, with the deploy user's login in place of {deploy-user}:\ndevopsy: |    $ devopsy @{deploy-user}@vm1: --ssh-keys-generate devopsy-blog --for blog\n"+
			"devopsy: | 2. make it without a target, and the server's admin then adds it:\ndevopsy: |    $ devopsy --ssh-keys-generate devopsy-blog\n") {
		t.Errorf("a project user's name at a project user's address, no deploy user known (%d):\n%s", code, out)
	}
	if ssh, err := exec.LookPath("ssh"); err == nil {
		cfg := filepath.Join(tmp, "ssh_config")
		write(t, cfg, "Host vm1\n  User devopsy\n", 0o644)
		gssh := filepath.Join(bin, "gssh")
		write(t, gssh, "#!/bin/sh\nif [ \"$1\" = -G ]; then exec "+ssh+" -F "+cfg+" \"$@\"; fi\nexec "+filepath.Join(bin, "fakessh")+" \"$@\"\n", 0o755)
		cmd := exec.Command(binary, "@devopsy-shop@vm1:", "--ssh-keys-generate", "devopsy-blog")
		cmd.Dir = project
		cmd.Env = []string{"DEVOPSY_HOME=" + home, "DEVOPSY_SSH_COMMAND=" + gssh, "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
		if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "devopsy: |    $ devopsy @devopsy@vm1: --ssh-keys-generate devopsy-blog --for blog\n") {
			t.Errorf("a project user's name at a project user's address, the deploy user by ssh -G (%d):\n%s", cmd.ProcessState.ExitCode(), out)
		}
	}
	asUser := filepath.Join(tmp, "as-user")
	if out, code := run(true, "@devopsy-shop@vm1:", "--ssh-keys-generate", "--for", "shop", "--out", asUser); code == 0 || !strings.Contains(out, "devopsy-shop is a project user") || !strings.Contains(out, "--ssh-keys-generate --for shop --out "+asUser) || fileExists(asUser) {
		t.Errorf("generate asked as the project user (%d):\n%s", code, out)
	}
}

// run2 is a test helper returning only the output.
func run2(t *testing.T, run func(string, ...string) (string, int), args ...string) string {
	t.Helper()
	out, _ := run("", args...)
	return out
}

// --release without a target runs defaults:' release steps in place:
// prepare, the variables check, the images as build mode gets them, run.
// A step that only runs on a target refuses before anything runs.
func TestLocalRelease(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, ".devopsy")
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: x}}\n", 0o644)
	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults:\n  mode: image\n  release: {before: [local: push], prepare: secrets, run: deploy}\nenvironments: {prod: {}}\n", 0o644)
	write(t, filepath.Join(dir, "commands", "secrets"), "#!/bin/sh\n## Description: s\necho SECRETS in $PWD\n", 0o755)
	write(t, filepath.Join(dir, "commands", "deploy"), "#!/bin/sh\n## Description: d\necho DEPLOY\n", 0o755)
	write(t, filepath.Join(dir, "commands", "push"), "#!/bin/sh\n## Description: p\necho PUSH\n", 0o755)
	out, code := runDevopsy(t, tmp, nil, "--release")
	if code != 0 {
		t.Fatalf("--release (%d):\n%s", code, out)
	}
	order := []string{"SECRETS in " + tmp, "[compose]", "[--profile][*][pull][--quiet][--ignore-buildable]", "[build][--pull]", "DEPLOY"}
	at := 0
	for _, want := range order {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("--release: %q missing or out of order:\n%s", want, out)
		}
		at += i + len(want)
	}
	if strings.Contains(out, "PUSH") {
		t.Errorf("--release ran a before step:\n%s", out)
	}

	write(t, filepath.Join(dir, "commands", "deploy"), "#!/bin/sh\n## Description: d\n## Run: target\necho DEPLOY\n", 0o755)
	out, code = runDevopsy(t, tmp, nil, "--release")
	if code == 0 || strings.Contains(out, "SECRETS") || !strings.Contains(out, "a release step: deploy runs only on a target") {
		t.Errorf("--release with a target-only step (%d):\n%s", code, out)
	}
}

// --destroy without a target runs defaults:' destroy step in place: with
// --yes, or after the project's name at a terminal; never without either.
func TestLocalDestroy(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, ".devopsy")
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: x}}\n", 0o644)
	write(t, filepath.Join(dir, "config.yaml"), "project: app\nenvironments: {prod: {}}\n", 0o644)
	write(t, filepath.Join(dir, "commands", "destroy"), "#!/bin/sh\n## Description: d\necho DESTROYED in $PWD\n", 0o755)
	// Without a step: devopsy's part alone, mnt left alone when empty.
	out, code := runDevopsy(t, tmp, nil, "--destroy", "--yes")
	if code != 0 || strings.Contains(out, "DESTROYED") || !strings.Contains(out, "[down][--volumes][--remove-orphans][--rmi][local]") || strings.Contains(out, "[find]") {
		t.Errorf("--destroy without a step (%d):\n%s", code, out)
	}

	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults: {destroy: destroy}\nenvironments: {prod: {}}\n", 0o644)
	// Its fix is the command that asked with --yes, never the session's outer one (a project
	// command running it), which may take --yes for anything.
	out, code = runDevopsy(t, tmp, []string{remote.CommandEnv + "=devopsy @prod cleanup"}, "--destroy")
	if code == 0 || strings.Contains(out, "DESTROYED") || !strings.Contains(out, "devopsy: error: nothing removed: no terminal to confirm it on") || !strings.Contains(out, "devopsy: | add --yes:\ndevopsy: | $ devopsy --destroy --yes\n") || strings.Contains(out, "cleanup --yes") {
		t.Errorf("--destroy without --yes or a terminal (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dir, "mnt", "db", "data"), "x", 0o644)
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	out, code = runDevopsy(t, tmp, []string{"DOCKER_LOG=" + dockerLog}, "--destroy", "--yes")
	if code != 0 || !strings.Contains(out, "DESTROYED in "+tmp) || !strings.Contains(out, "[find][/mnt][-mindepth][1][-delete]") {
		t.Errorf("--destroy --yes (%d):\n%s", code, out)
	}
	// Its container labeled as devopsy's, and none listed to be removed by their labels: without
	// a target nothing holds a lock, so another terminal's may run.
	calls := readString(dockerLog)
	if !strings.Contains(out, "[--label][devopsy.env=app][--label][devopsy.task=destroy]") || !strings.Contains(calls, "run --rm --name devopsy-destroy-app-") || strings.Contains(calls, "--filter") {
		t.Errorf("--destroy --yes, devopsy's containers:\n%s\ndocker's calls:\n%s", out, calls)
	}
	write(t, filepath.Join(dir, "commands", "destroy"), "#!/bin/sh\n## Description: d\nexit 3\n", 0o755)
	out, code = runDevopsy(t, tmp, nil, "--destroy", "--yes")
	if code != 3 || strings.Contains(out, "[down]") || !strings.Contains(out, "nothing removed") {
		t.Errorf("--destroy with a failing step (%d):\n%s", code, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("--destroy removed the project: %v", err)
	}
}

// --releases remove takes releases away by id, a unique prefix or failed,
// after resolving every word: the current release, or a word naming none,
// refuses them all; without a terminal it needs --yes.
func TestReleasesRemove(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n", 0o755)
	server := filepath.Join(tmp, "app", "prod")
	project := filepath.Join(tmp, "src", "app")
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n prod:\n  mode: image\n  release: deploy\n", 0o644)
	write(t, filepath.Join(dot, ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\n## Run: target\nexit ${FAIL_REMOTE:-0}\n", 0o755)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
	run := func(extra []string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = append(append([]string{"DEVOPSY_HOME=" + t.TempDir()}, env...), extra...)
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	releases := func() []string {
		entries, _ := os.ReadDir(filepath.Join(server, "releases"))
		var ids []string
		for _, e := range entries {
			ids = append(ids, e.Name())
		}
		return ids
	}
	for i, extra := range [][]string{nil, {"FAIL_REMOTE=1"}, nil, {"FAIL_REMOTE=1"}, nil} {
		if out, code := run(extra, "@prod", "--release"); (code == 0) != (extra == nil) {
			t.Fatalf("release %d (%d):\n%s", i+1, code, out)
		}
	}
	ids := releases()
	if len(ids) != 5 {
		t.Fatalf("releases: %v", ids)
	}
	first, failed1, current := ids[0], ids[1], ids[4]

	if out, code := run(nil, "@prod", "--releases", "remove", first); code == 0 || !strings.Contains(out, "add --yes") && !strings.Contains(out, "Add --yes") {
		t.Errorf("without a terminal or --yes (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@prod", "--releases", "remove", first, current, "--yes"); code == 0 || !strings.Contains(out, "release "+current+" is the current one of @prod: nothing removed") {
		t.Errorf("the current one (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@prod", "--releases", "remove", "1999", "--yes"); code == 0 || !strings.Contains(out, "@prod has no release 1999: nothing removed") {
		t.Errorf("an unknown id (%d):\n%s", code, out)
	}
	if out, code := run(nil, "@prod", "--releases", "drop", first); code != 2 || !strings.Contains(out, "--releases takes no drop\ndevopsy: | usage: devopsy @prod --releases [--borders | --no-borders]\n") {
		t.Errorf("another word (%d):\n%s", code, out)
	}
	if got := releases(); len(got) != 5 {
		t.Fatalf("a refused remove removed something: %v", got)
	}

	// failed and an id together, the id by its full name.
	out, code := run(nil, "@prod", "--releases", "remove", "failed", first, "--yes")
	if code != 0 || !strings.Contains(out, "removed release "+failed1) {
		t.Fatalf("remove failed and %s (%d):\n%s", first, code, out)
	}
	if got := strings.Join(releases(), " "); got != ids[2]+" "+ids[4] {
		t.Errorf("left %s, want %s %s", got, ids[2], ids[4])
	}
	if out, code := run(nil, "@prod", "--releases", "remove", "failed", "--yes"); code != 0 || !strings.Contains(out, "devopsy: no failed releases") {
		t.Errorf("no failed releases left (%d):\n%s", code, out)
	}
	// Each release's line, then its images (the fake docker's output).
	if out, code := run(nil, "@prod", "--releases"); code != 0 || !strings.Contains(out, "* "+current) || strings.Count(out, "\n    ") != 2 || strings.Count(out, "\n") != 4 {
		t.Errorf("listing (%d):\n%s", code, out)
	}
}

// Refusals offer the command meant as a fix, never in their words, and one that edits what was
// typed (an address to add before the flag) says it in words, with an example: --release and
// --reload given arguments, --environments with no server.
func TestLocalRefusalsOfferTheirCommandsAsFixes(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: shop\nenvironments:\n  prod:\n    release: deploy\n", 0o644)
	for _, c := range []struct {
		args  []string
		cmds  []string
		words string
	}{
		{[]string{"--release", "x"}, []string{"$ devopsy --release", "a target's, its address before --release"}, "takes no argument: devopsy --release ("},
		{[]string{"--reload", "x"}, []string{"$ devopsy --reload", "a target's, its address before --reload"}, "takes no argument: devopsy --reload ("},
		{[]string{"--environments"}, []string{"name it before --environments (@vm1:, say)"}, "<server>"},
	} {
		out, code := runDevopsy(t, project, nil, c.args...)
		if code == 0 || strings.Contains(out, c.words) {
			t.Errorf("%v: the command in the words (%d):\n%s", c.args, code, out)
			continue
		}
		for _, cmd := range c.cmds {
			if !strings.Contains(out, cmd+"\n") || !strings.Contains(out, "to fix it") {
				t.Errorf("%v: %q is not a fix:\n%s", c.args, cmd, out)
			}
		}
	}
}

// A command line devopsy cannot run as typed is a usage error, before any connection: exit
// 2, its first line naming the word refused (else what is missing), its usage under it but
// where none fits (an address missing, a word or a lone flag devopsy does not know).
// --snapshot given one of --snapshots' words says which flag takes it. Without a target,
// --release and --reload name it too.
func TestUsageErrors(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	srv := "@devopsy@one:"
	// Project commands by where they run (cli.CommandRun.Check).
	write(t, filepath.Join(s.dot, "commands", "needy"), "#!/bin/sh\n## Needs a target\n## Needs: target\necho ran\n", 0o755)
	write(t, filepath.Join(s.dot, "commands", "aimed"), "#!/bin/sh\n## Runs on a target\n## Run: target\necho ran\n", 0o755)
	write(t, filepath.Join(s.dot, "commands", "here"), "#!/bin/sh\n## Runs here\n## Run: local\necho ran\n", 0o755)
	for _, c := range []struct {
		args []string
		// want is the start of what it says; noUsage, that no usage follows it.
		want    string
		noUsage bool
	}{
		{[]string{"@prod", "--reload", "--yes"}, "devopsy: error: --reload takes no --yes\ndevopsy: | usage: devopsy @prod --reload\n", false},
		{[]string{"@prod", "--snapshot", "restore", "20260101000000"}, "devopsy: error: --snapshot takes no restore\ndevopsy: | usage: devopsy @prod --snapshot\ndevopsy: | --snapshots restore does that, with the snapshot's id\n", false},
		{[]string{srv, "--project-users", "add", "shop", "--yes"}, "devopsy: error: --project-users add takes no --yes\ndevopsy: | usage: devopsy @devopsy@one: --project-users [list | add <project> |", false},
		{[]string{"--reload", "x"}, "devopsy: error: --reload " + vocab.NoTarget + " takes no x\ndevopsy: | usage: devopsy --reload\n", false},
		{[]string{"--release", "x"}, "devopsy: error: --release " + vocab.NoTarget + " takes no x\ndevopsy: | usage: devopsy --release\n", false},
		{[]string{"--destroy", "--force"}, "devopsy: error: --destroy takes no --force\ndevopsy: | usage: devopsy --destroy [--yes]\n", false},
		{[]string{"@prod", "--release", "deploy"}, "devopsy: error: --release takes no deploy\n", false},
		{[]string{"@dev", "--rollback", "--from", "@prod"}, "devopsy: error: --rollback takes no --from\n", false},
		{[]string{"@prod", "--release", "--from"}, "devopsy: error: --release takes no --from\n", false},
		{[]string{"@prod", "--release-sync", "--accept-image"}, "devopsy: error: --release-sync --accept-image needs <service>[,<service>...]\ndevopsy: | usage: devopsy @prod --release-sync ", false},
		{[]string{"@prod", "--releases", "drop", "x"}, "devopsy: error: --releases takes no drop\n", false},
		{[]string{"@prod", "--releases", "remove"}, "devopsy: error: --releases remove needs <id>|failed...\ndevopsy: | usage: devopsy @prod --releases remove <id>|failed... [--yes]\n", false},
		{[]string{"@prod", "--releases", "--borders", "--no-borders"}, "devopsy: error: --releases --borders takes no --no-borders\n", false},
		{[]string{"@prod", "--snapshots", "export"}, "devopsy: error: --snapshots export needs <id>\ndevopsy: | usage: devopsy @prod --snapshots export <id> > <file>\n", false},
		{[]string{"@prod", "--snapshots", "import", "x"}, "devopsy: error: --snapshots import takes no x\n", false},
		{[]string{"@prod", "--snapshots", "restore"}, "devopsy: error: --snapshots restore needs <id>\n", false},
		{[]string{"@prod", "--snapshots", "restore", "1", "--accept-image", "app"}, "devopsy: error: --snapshots restore takes no --accept-image\n", false},
		{[]string{"@prod", "--snapshots", "--borders", "remove", "1"}, "devopsy: error: --snapshots remove takes no --borders\n", false},
		{[]string{"@prod", "--vars", "get"}, "devopsy: error: --vars get needs <KEY>\n", false},
		{[]string{"@prod", "--vars", "get", "A", "B"}, "devopsy: error: --vars get takes no B\n", false},
		{[]string{"@prod", "--vars", "set"}, "devopsy: error: --vars set needs <KEY>...\n", false},
		{[]string{"@prod", "--vars", "set", "A=b"}, "devopsy: error: --vars set takes no A=b\n", false},
		{[]string{"@prod", "--vars", "frob"}, "devopsy: error: --vars takes no frob\n", false},
		{[]string{"@prod", "--vars", "get", "--show", "A"}, "devopsy: error: --vars get takes no --show\n", false},
		{[]string{"@prod", "--log", "a", "b"}, "devopsy: error: --log takes no b\n", false},
		{[]string{"@prod", "--destroy", "--force"}, "devopsy: error: --destroy takes no --force\ndevopsy: | usage: devopsy @prod --destroy [--yes] [--purge]\n", false},
		{[]string{"@prod", "--sync", "--bogus"}, "devopsy: error: --sync takes no --bogus\ndevopsy: | usage: devopsy @prod --sync ", false},
		{[]string{"@dev", "--reset", "--from"}, "devopsy: error: --reset takes no --from\n", false},
		{[]string{"@dev", "--inherit", "x"}, "devopsy: error: --inherit takes no x\n", false},
		{[]string{"@prod", "--export"}, "devopsy: error: --export needs <service>\ndevopsy: | usage: devopsy @prod --export <service>\n", false},
		{[]string{"@prod", "--export", "a", "b"}, "devopsy: error: --export takes no b\n", false},
		{[]string{"--export", "-x"}, "devopsy: error: --export takes no -x\ndevopsy: | usage: devopsy --export <service>\n", false},
		{[]string{"--import"}, "devopsy: error: --import needs <service>\n", false},
		{[]string{"--import", "a", "--resolved", "--accept-image", "b"}, "devopsy: error: --import --resolved takes no --accept-image\n", false},
		{[]string{"@prod", "--import", "a", "--accept-image"}, "devopsy: error: --import --accept-image needs <service>[,<service>...]\n", false},
		{[]string{srv, "--ssh-keys", "bogus"}, "devopsy: error: --ssh-keys takes no bogus\n", false},
		{[]string{srv, "--ssh-keys", "add"}, "devopsy: error: --ssh-keys add needs <public key file>\n", false},
		{[]string{srv, "--ssh-keys", "--for"}, "devopsy: error: --ssh-keys --for needs <project>\n", false},
		{[]string{srv, "--ssh-keys", "--for", "Shop!"}, "devopsy: error: --ssh-keys --for takes no Shop!\n", false},
		{[]string{srv, "--ssh-keys", "list", "--restricted"}, "devopsy: error: --ssh-keys list takes no --restricted\n", false},
		{[]string{"--ssh-keys-generate", "--for", "shop"}, "devopsy: error: --ssh-keys-generate " + vocab.NoTarget + " takes no --for\n", false},
		{[]string{"--ssh-keys-generate", "--out"}, "devopsy: error: --ssh-keys-generate --out needs <file>\n", false},
		// A name is required with neither --restricted nor --for, with a target too.
		{[]string{"--ssh-keys-generate"}, "devopsy: error: --ssh-keys-generate needs <name>\ndevopsy: | usage: devopsy --ssh-keys-generate <name> [--out <file>]\ndevopsy: | usage: devopsy --ssh-keys-generate --restricted [<name>] [--out <file>]\n", false},
		// A key's name takes a dot, never first.
		{[]string{"--ssh-keys-generate", ".ci"}, "devopsy: error: --ssh-keys-generate takes no .ci\n", false},
		{[]string{"--ssh-keys-generate", "mine.pub"}, "devopsy: error: --ssh-keys-generate takes no mine.pub\n", false},
		{[]string{srv, "--ssh-keys-generate", "--out", "/k"}, "devopsy: error: --ssh-keys-generate needs <name>\n", false},
		{[]string{srv, "--project-users", "drop"}, "devopsy: error: --project-users takes no drop\n", false},
		{[]string{srv, "--project-users", "setup", "door"}, "devopsy: error: --project-users setup takes no door\n", false},
		{[]string{srv, "--server-info", "--yaml"}, "devopsy: error: --server-info takes no --yaml\ndevopsy: | usage: devopsy @devopsy@one: --server-info [--json | --borders | --no-borders]\n", false},
		{[]string{"--server-info", "--json", "--borders"}, "devopsy: error: --server-info --json takes no --borders\ndevopsy: | usage: devopsy --server-info ", false},
		{[]string{"@prod", "--status", "--yaml"}, "devopsy: error: --status takes no --yaml\n", false},
		{[]string{"--status", "--yaml"}, "devopsy: error: --status takes no --yaml\ndevopsy: | usage: devopsy --status ", false},
		{[]string{srv, "--server-setup", "--root"}, "devopsy: error: --server-setup --root needs <dir>\n", false},
		{[]string{srv, "--server-setup", "--force"}, "devopsy: error: --server-setup takes no --force\n", false},
		{[]string{srv, "--gc", "--all"}, "devopsy: error: --gc takes no --all\n", false},
		{[]string{srv, "--reboot", "now"}, "devopsy: error: --reboot takes no now\n", false},
		{[]string{srv, "--environments", "x"}, "devopsy: error: --environments takes no x\n", false},
		{[]string{srv, "--upgrade", "v1", "v2"}, "devopsy: error: --upgrade v1 takes no v2\n", false},
		{[]string{srv, "--upgrade", "notatag"}, "devopsy: error: --upgrade takes no notatag\n", false},
		{[]string{"--upgrade", "--x"}, "devopsy: error: --upgrade takes no --x\ndevopsy: | usage: devopsy --upgrade [<vX.Y.Z>]\n", false},
		{[]string{"--upgrade", "notatag"}, "devopsy: error: --upgrade takes no notatag\n", false},
		{[]string{srv, "--match-server-version", "x"}, "devopsy: error: --match-server-version takes no x\n", false},
		{[]string{srv, "--ssh-config", "x"}, "devopsy: error: --ssh-config takes no x\n", false},
		{[]string{srv, "--shell-host", "--root", "x"}, "devopsy: error: --shell-host --root takes no x\n", false},
		{[]string{"--upgrade", "v1", "v2"}, "devopsy: error: --upgrade v1 takes no v2\ndevopsy: | usage: devopsy --upgrade [<vX.Y.Z>]\n", false},
		{[]string{"--init", "a", "b"}, "devopsy: error: --init a takes no b\ndevopsy: | usage: devopsy --init [<project>]\n", false},
		{[]string{"--completion"}, "devopsy: error: --completion needs bash|fish|zsh\ndevopsy: | usage: devopsy --completion <shell>\n", false},
		{[]string{"--completion", "tcsh"}, "devopsy: error: --completion takes no tcsh\n", false},
		{[]string{"--ai-skill", "print"}, "devopsy: error: --ai-skill takes no print\n", false},
		{[]string{"--ai-skill", "--global"}, "devopsy: error: --ai-skill takes no --global\n", false},
		{[]string{"--probe"}, "devopsy: error: --probe needs <host>...\n", false},
		{[]string{"--probe", "--ip", "nope", "example.com"}, "devopsy: error: --probe --ip takes no nope\n", false},
		{[]string{"--server-setup-howto", "processes", "more"}, "devopsy: error: --server-setup-howto takes no more\n", false},
		{[]string{"--environments", "x"}, "devopsy: error: --environments takes no x\ndevopsy: | usage: devopsy --environments\n", false},
		{[]string{"--env", "x"}, "devopsy: error: --env takes no x\ndevopsy: | usage: devopsy --env [--show]\n", false},
		{[]string{"--context-hash", "a", "b"}, "devopsy: error: --context-hash a takes no b\n", false},
		{[]string{"--debug", "env", "--x"}, "devopsy: error: --debug env takes no --x\n", false},
		{[]string{"--debug", "labels", "x"}, "devopsy: error: --debug labels takes no x\n", false},
		{[]string{"--debug", "lables"}, "devopsy: error: --debug takes no lables\n", false},
		{[]string{"--debug", "capabilities", "x"}, "devopsy: error: --debug capabilities takes no x\n", false},
		{[]string{"--debug", "imports", "x"}, "devopsy: error: --debug imports takes no x\n", false},
		{[]string{"--debug", "schema", "--user", "x"}, "devopsy: error: --debug schema takes no x\n", false},
		{[]string{"--debug", "environments", "a", "b"}, "devopsy: error: --debug environments takes no b\n", false},
		{[]string{"@prod", "--debug", "labels", "x"}, "devopsy: error: --debug labels takes no x\n", false},
		{[]string{"@prod", "--debug", "environments"}, "devopsy: error: --debug takes no environments\n", false},
		{[]string{"@dev", "--release-no-sync", "--from", "@prod"}, "devopsy: error: --release-no-sync takes no --from\n", false},
		{[]string{"--import", "db", "--resolved"}, "devopsy: error: --import " + vocab.NoTarget + " takes no --resolved\n", false},
		{[]string{"--import", "db", "--accept-image", "app"}, "devopsy: error: --import " + vocab.NoTarget + " takes no --accept-image\n", false},
		{[]string{"--init", "--x"}, "devopsy: error: --init takes no --x\n", false},
		{[]string{"--init", "Shop!"}, "devopsy: error: --init takes no Shop!\n", false},
		{[]string{"--probe", "--ip"}, "devopsy: error: --probe --ip needs <server ip>\n", false},
		{[]string{"--probe", "example.com", "--ip"}, "devopsy: error: --probe --ip needs <server ip>\n", false},
		{[]string{"--ssh-option", "nokey"}, "devopsy: error: --ssh-option takes no nokey\n", false},
		{[]string{"--ssh-option"}, "devopsy: error: --ssh-option needs <key=value>\n", false},
		{[]string{"--version", "x"}, "devopsy: error: --version takes no x\ndevopsy: | usage: devopsy --version [--json]\n", false},
		{[]string{"--version", "--json", "x"}, "devopsy: error: --version takes no x\ndevopsy: | usage: devopsy --version [--json]\n", false},
		{[]string{"--help", "x"}, "devopsy: error: --help takes no x\ndevopsy: | usage: devopsy --help\n", false},
		{[]string{"@prod", "--help", "x"}, "devopsy: error: --help takes no x\ndevopsy: | usage: devopsy @prod --help\n", false},
		{[]string{"--context-hash", "a", "b"}, "devopsy: error: --context-hash a takes no b\ndevopsy: | usage: devopsy --context-hash [<service>]\n", false},
		{[]string{remote.SyncKeyFlag, "add", "1", "/b"}, "devopsy: error: " + remote.SyncKeyFlag + " add needs <to> reset|- <blob>\n", false},
		// Both of the step's usages name every word an apply takes (applyUsage).
		{[]string{remote.ServerSetupFlag, "apply", "--bogus"}, "devopsy: error: " + remote.ServerSetupFlag + " apply takes no --bogus\ndevopsy: | usage: devopsy " + remote.ServerSetupFlag + " apply " + applyUsage + "\n", false},
		{[]string{remote.ServerSetupFlag, "apply", "--upgraded-from=0.1.0"}, "devopsy: error: " + remote.ServerSetupFlag + " apply takes no --upgraded-from=0.1.0\ndevopsy: | usage: devopsy " + remote.ServerSetupFlag + " apply " + applyUsage + "\ndevopsy: | it goes with --upgrade only\n", false},
		{[]string{remote.ServerSetupFlag, "apply", "--upgrade", "--upgraded-from=" + strings.Repeat("9", 65)}, "devopsy: error: " + remote.ServerSetupFlag + " apply takes no --upgraded-from=" + strings.Repeat("9", 65) + "\ndevopsy: | usage: devopsy " + remote.ServerSetupFlag + " apply " + applyUsage + "\ndevopsy: | it takes a version of at most 64 bytes\n", false},
		// A hidden flag's words judged before anything is read: outside a release too.
		{[]string{cli.ReleaseStepsFlag, "rollback", "x"}, "devopsy: error: " + cli.ReleaseStepsFlag + " rollback takes no x\n", false},
		{[]string{cli.ReleaseStepsFlag, "sideways", "run"}, "devopsy: error: " + cli.ReleaseStepsFlag + " takes no sideways\n", false},
		{[]string{remote.ServerSetupFlag, "bogus"}, "devopsy: error: " + remote.ServerSetupFlag + " takes no bogus\ndevopsy: | usage: devopsy " + remote.ServerSetupFlag + " facts [--root <path>] | apply " + applyUsage + "\n", false},
		{[]string{remote.RebootStepFlag, "look", "5"}, "devopsy: error: " + remote.RebootStepFlag + " look takes no 5\n", false},
		// What devopsy runs on servers says it the same way, a usage of its own.
		{[]string{"--say", "info"}, "devopsy: error: --say info needs <message>\ndevopsy: | usage: devopsy --say info|warning|error ", false},
		{[]string{"--images", "check"}, "devopsy: error: --images needs --name <compose name>\n", false},
		{[]string{"--release-id"}, "devopsy: error: --release-id needs <releases dir>\n", false},
		// No usage fits these.
		{[]string{"--frobnicate"}, "devopsy: error: --frobnicate is not a devopsy flag\n", true},
		{[]string{"@prod", "--frobnicate"}, "devopsy: error: --frobnicate is not a devopsy flag\n", true},
		{[]string{"--sync"}, "devopsy: error: --sync needs a target\n", true},
		{[]string{srv, "--releases"}, "devopsy: error: --releases needs an environment\n", true},
		// A bare name that is neither the project's, which as a server lacks its environment:
		// both readings said.
		{[]string{"@devopsy@one", "--snapshot"}, "devopsy: error: devopsy@one is no environment or alias of this project; as a server, --snapshot needs an environment\n", true},
		{[]string{"@prd", "--releases"}, "devopsy: error: prd is no environment or alias of this project; as a server, --releases needs an environment\n", true},
		// An address that is none by its grammar.
		{[]string{"@", "--releases"}, "devopsy: error: @: not an address", true},
		{[]string{"@a/b/c", "--releases"}, "devopsy: error: @a/b/c: instance \"a/b\"", true},
		{[]string{"@Prod", "--releases"}, "devopsy: error: Prod is no environment or alias of this project; as a server, --releases needs an environment\ndevopsy: | @Prod: environment \"Prod\": names are lowercase\n", true},
		{[]string{"@:prod", "--releases"}, "devopsy: error: @:prod: the server before : is empty", true},
		// A hint's placeholder copied unchanged, named with what goes in its place, before ssh
		// or the grammar's other words (a server named alone before a command that needs an
		// environment included): bare, alone or in an environment's address, a server's own
		// colon parting it from the words.
		{[]string{"@devopsy@{server}", "--server-info"}, "devopsy: error: @devopsy@{server}: {server} is a placeholder\ndevopsy: | to fix it:\ndevopsy: | type the server's address in place of {server}\n", true},
		{[]string{"@devopsy@{server}:", "--server-setup"}, "devopsy: error: @devopsy@{server}: {server} is a placeholder\n", true},
		{[]string{"@{server}:", "ps"}, "devopsy: error: @{server}: {server} is a placeholder\ndevopsy: | to fix it:\ndevopsy: | type the server's address in place of {server}\n", true},
		{[]string{"@devopsy@{server}:", "ps"}, "devopsy: error: @devopsy@{server}: {server} is a placeholder\ndevopsy: | to fix it:\ndevopsy: | type the server's address in place of {server}\n", true},
		{[]string{"@{deploy-user}@one:", "--gc"}, "devopsy: error: @{deploy-user}@one: {deploy-user} is a placeholder\ndevopsy: | to fix it:\ndevopsy: | type the deploy user's login in place of {deploy-user}\n", true},
		{[]string{"@{environment}", "--releases"}, "devopsy: error: @{environment}: {environment} is a placeholder\ndevopsy: | to fix it:\ndevopsy: | type the environment's address in place of {environment}\n", true},
		{[]string{"@one:{environment}", "--status"}, "devopsy: error: @one:{environment}: {environment} is a placeholder\n", true},
		{[]string{"@pro{d", "--releases"}, "devopsy: error: @pro{d: no address holds a brace\n", true},
		{[]string{"needy"}, "devopsy: error: needy needs a target", true},
		{[]string{"aimed"}, "devopsy: error: aimed runs only on a target", true},
		{[]string{"@prod", "here"}, "devopsy: error: here runs only " + vocab.Operator.On + " and takes no address", true},
	} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, c.args...)
		if code != cli.UsageCode || !strings.HasPrefix(out, c.want) || strings.Contains(out, "devopsy: | usage: ") == c.noUsage || fileExists(s.sshLog) {
			t.Errorf("%v (%d):\n%s", c.args, code, out)
		}
	}
	// A command after --shell-host runs at an environment: offered with the command's
	// placeholder at one, in words on a server named alone, which has none to offer it at.
	for args, want := range map[string]string{
		"@prod --shell-host ls":                "devopsy: | for one command, with the command in place of {command}:\ndevopsy: | $ devopsy @prod {command}\n",
		"@devopsy@one: --shell-host ls":        "devopsy: | for one command, type an environment's address (@devopsy@one:prod, say) in place of @devopsy@one: --shell-host\n",
		"@devopsy@one: --shell-host --root ls": "in place of @devopsy@one: --shell-host --root\n",
	} {
		if out, code := s.run(nil, strings.Fields(args)...); code != cli.UsageCode || !strings.Contains(out, want) {
			t.Errorf("%s (%d):\n%s", args, code, out)
		}
	}
	// In a session on a server, the usage names the session's addresses, typed there by none.
	session := []string{remote.AddressEnv + "=vm1:prod", remote.HintAddressEnv + "=vm1:prod", remote.ServerEnv + "=vm1:"}
	for args, want := range map[string]string{
		"--env x":                "devopsy: | usage: devopsy @vm1:prod --env [--show]\n",
		"--server-info --yaml":   "devopsy: | usage: devopsy @vm1: --server-info [--json | --borders | --no-borders]\n",
		"--status --json --yaml": "devopsy: | usage: devopsy @vm1:prod --status [--json | --borders | --no-borders]\n",
	} {
		if out, code := s.run(session, strings.Fields(args)...); code != cli.UsageCode || !strings.Contains(out, want) {
			t.Errorf("%s in a session (%d):\n%s", args, code, out)
		}
	}
	// What is not configured is config, an address of a server's environment the project lacks
	// or a project with no project: (exit 1), whether or not the address reads as a server.
	if out, code := s.run(nil, "@devopsy@one:nosuch", "--releases"); code != 1 || !strings.Contains(out, "no environment \"nosuch\"") {
		t.Errorf("@devopsy@one:nosuch (%d):\n%s", code, out)
	}
	// Outside a project, a bare name is an alias's, and one not configured is config, whatever
	// characters an alias's name may hold.
	for _, addr := range []string{"@shop.prd", "@shopprd"} {
		if out, code := runDevopsy(t, t.TempDir(), nil, addr, "--releases"); code != 1 || !strings.Contains(out, "no alias") {
			t.Errorf("%s outside a project (%d):\n%s", addr, code, out)
		}
	}
	bare := t.TempDir()
	write(t, filepath.Join(bare, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(bare, ".devopsy", "config.yaml"), "environments:\n  prod: {}\n", 0o644)
	if out, code := runDevopsy(t, bare, nil, "@vm1", "--snapshot"); code != 1 || !strings.Contains(out, "set project:") {
		t.Errorf("@vm1 --snapshot with no project: (%d):\n%s", code, out)
	}
	// -h after an address is --help, never a lone flag devopsy does not know.
	if out, code := s.run(nil, "@prod", "-h"); code != 0 || !strings.Contains(out, "<flag> --help") {
		t.Errorf("@prod -h (%d):\n%s", code, out)
	}
}

// A local usage error is said before the env capability runs the project's code (computeEnv),
// one that fails included: devopsy --nope, --env x, a word that is no command, --context-hash
// a b; and --nope before the project is looked for, outside one too. Help, bare or --help,
// needs no environment: printed, the capability never run.
func TestUsageBeforeEnvCapability(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dot := filepath.Join(root, ".devopsy")
	ran := filepath.Join(root, "ran")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dot, "capabilities", "env", "compute"), "#!/bin/sh\ntouch "+ran+"\necho 'vault unreachable' >&2\nexit 1\n", 0o755)
	for _, args := range [][]string{{"--nope"}, {"--env", "x"}, {"frobnicate"}, {"--context-hash", "a", "b"}} {
		_ = os.Remove(ran)
		out, code := runDevopsy(t, root, nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%v: the env capability ran before the usage error", args)
		}
	}
	if out, code := runDevopsy(t, t.TempDir(), nil, "--nope"); code != cli.UsageCode {
		t.Errorf("--nope outside a project: exit %d, want %d:\n%s", code, cli.UsageCode, out)
	}
	for _, args := range [][]string{nil, {"--help"}, {"-h"}} {
		_ = os.Remove(ran)
		out, code := runDevopsy(t, root, nil, args...)
		if code != 0 || !strings.Contains(out, "devopsy: docker compose for projects") {
			t.Errorf("%v: exit %d:\n%s", args, code, out)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%v: the env capability ran for help", args)
		}
	}
}

// @<target> --env with a word it does not take is refused before any connection, by the
// check the server's devopsy makes (cli.EnvWords), as every other flag's usage error is.
func TestEnvUsageErrorBeforeConnecting(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	for _, args := range [][]string{{"@prod", "--env", "x"}, {"@prod", "--env", "--shw"}} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, args...)
		if code != cli.UsageCode || !strings.Contains(out, "devopsy: error: --env takes no "+args[2]+"\n") {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
		if fileExists(s.sshLog) {
			t.Errorf("%v opened a session before its usage error:\n%s", args, out)
		}
	}
}

// A project command's scope (cli.CheckCommand: needy needs a target, aimed runs only on a
// target) is a usage error said before the env capability runs the project's code (typed).
func TestCommandScopeBeforeEnvCapability(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dot := filepath.Join(root, ".devopsy")
	ran := filepath.Join(root, "ran")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dot, "capabilities", "env", "compute"), "#!/bin/sh\ntouch "+ran+"\necho 'vault unreachable' >&2\nexit 1\n", 0o755)
	write(t, filepath.Join(dot, "commands", "needy"), "#!/bin/sh\n## Needs a target\n## Needs: target\necho ran\n", 0o755)
	write(t, filepath.Join(dot, "commands", "aimed"), "#!/bin/sh\n## Runs on a target\n## Run: target\necho ran\n", 0o755)
	for _, args := range [][]string{{"needy"}, {"aimed"}} {
		_ = os.Remove(ran)
		out, code := runDevopsy(t, root, nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%v: the env capability ran before the usage error", args)
		}
	}
}

// A bare name that reads as a server where an environment is needed says both readings whatever
// the project's reading failed on: an environment it lacks, or a name none by its grammar (a
// server with its user, deploy@vm1, or in capitals).
func TestBareServerSaysBothReadings(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, addr := range []string{"@deploy@vm1", "@VM1"} {
		out, code := s.run(nil, addr, "--releases")
		name := strings.TrimPrefix(addr, "@")
		want := "devopsy: error: " + name + " is no environment or alias of this project; as a server, --releases needs an environment\n"
		if code != cli.UsageCode || !strings.HasPrefix(out, want) {
			t.Errorf("%s --releases (%d), want it to start %q:\n%s", addr, code, want, out)
		}
	}
}

// Outside a project a bare name not an alias exits 1 (no alias), and no fix offers it as a
// server with an environment: there no address but an alias names an environment.
func TestOutsideProjectOffersNoServerFix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, code := runDevopsy(t, dir, nil, "@prd", "--releases")
	if code != 1 || !strings.Contains(out, "no alias") {
		t.Fatalf("@prd --releases outside a project (%d):\n%s", code, out)
	}
	if strings.Contains(out, "$ devopsy @prd:<environment> --releases") {
		after, code := runDevopsy(t, dir, nil, "@prd:prod", "--releases")
		t.Errorf("outside a project the fix offers @prd:<environment>, which fails there too (%d):\n%s\nthe fix followed:\n%s", code, out, after)
	}
}

// --debug environments <address> loads the address typed as the first argument's
// (typedTarget): one none by its grammar exits 2, one naming nothing configured 1.
func TestDebugEnvironmentsAddressTyped(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"--debug", "environments", "@a/b/c"}, cli.UsageCode},
		{[]string{"--debug", "environments", "@"}, cli.UsageCode},
		{[]string{"--debug", "environments", "--yaml", "@a/b/c"}, cli.UsageCode},
		{[]string{"--debug", "environments", "nosuch"}, 1},
		{[]string{"--debug", "environments", "--yaml", "nosuch"}, 1},
	} {
		if out, code := s.run(nil, c.args...); code != c.want {
			t.Errorf("%v: exit %d, want %d:\n%s", c.args, code, c.want, out)
		}
	}
}

// An environment with no release steps is shown the same run step in
// either mode, with no --pull: devopsy fetches the images before the
// switch, and a project user's door refuses a --pull but never.
func TestMissingStepsExample(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{remote.ModeImage, remote.ModeBuild} {
		got := missingSteps(&remote.Target{Name: "prod", File: "/p/.devopsy/config.yaml", Mode: mode}, "release")
		if !strings.Contains(got, "      release: up -d --wait --remove-orphans\n") || strings.Contains(got, "--pull") {
			t.Errorf("mode %s:\n%s", mode, got)
		}
	}
}

// --ssh-keys shows each key's fields as they show (report.Copyable), its
// options and comment too: a key's line is anyone's with the key to write.
func TestSSHKeysShownEscaped(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	if err := testfile.Sha256Sum(bin); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(tmp, ".ssh", "authorized_keys"),
		"command=\"\x1b[2Jx\" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g sample@test\x1b[1m\n", 0o600)
	cmd := exec.Command(binary, "@prod", "--ssh-keys")
	cmd.Dir = project
	cmd.Env = []string{"DEVOPSY_HOME=" + t.TempDir(), "DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "sample@test") {
		t.Fatalf("the control: the key not listed:\n%s", out)
	}
	if !strings.Contains(string(out), `\x1b[2Jx`) || !strings.Contains(string(out), `sample@test\x1b[1m`) {
		t.Errorf("a key's options and comment not shown escaped:\n%q", out)
	}
}

// --vars set's prompt at a terminal names the value it asks for, and says when what is typed
// stays hidden, which otherwise reads as a hang; Enter alone saves an empty value, which the
// set says.
func TestVarsSetPromptSaysHidden(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	if out, code := atTerminalRun(t, s, "hello\n", "@prod", "--vars", "set", "GREETING"); !strings.Contains(out, "devopsy: value of GREETING (hidden): ") {
		t.Errorf("a hidden value's prompt (%d):\n%s", code, out)
	}
	if out, code := atTerminalRun(t, s, "info\n", "@prod", "--vars", "set", "--show", "LOG_LEVEL"); !strings.Contains(out, "devopsy: value of LOG_LEVEL: ") || strings.Contains(out, "hidden") {
		t.Errorf("a shown value's prompt (%d):\n%s", code, out)
	}
	if out, code := atTerminalRun(t, s, "\n", "@prod", "--vars", "set", "GREETING"); code != 0 || !strings.Contains(out, "devopsy: GREETING saved on @prod\ndevopsy: | an empty value\n") {
		t.Errorf("an empty value at the prompt (%d):\n%s", code, out)
	}
}

// unzstdHelper writes file to stdout, decompressed when it is zstd: the sync fakes' unzstd.
func unzstdHelper(file string) int {
	f, err := os.Open(file)
	if err != nil {
		return 1
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var in io.Reader = r
	if magic, _ := r.Peek(4); bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		d, err := zstd.NewReader(r)
		if err != nil {
			return 1
		}
		defer d.Close()
		in = d
	}
	if _, err := io.Copy(os.Stdout, in); err != nil {
		return 1
	}
	return 0
}

// Every interrupt a command exits on is errInterrupted in its error's chain, which failErr exits
// 130 for: one built in words of its own ("interrupted: ...") would exit 1. The sites whose run
// a test drives (an import's, an export's, a push's reflink check, a take's) check the exit
// too; this keeps the others' words from coming back.
func TestInterruptsWrapErrInterrupted(t *testing.T) {
	t.Parallel()
	own := regexp.MustCompile(`errors\.New\("interrupted|Errorf\("interrupted|\bfail\("[^"]*interrupted`)
	for _, f := range sources.Go(t, false) {
		if !strings.HasPrefix(f.Path, "cmd/devopsy/") {
			continue
		}
		for i, line := range strings.Split(string(f.Data), "\n") {
			if own.MatchString(line) && !strings.Contains(line, "var errInterrupted") {
				t.Errorf("%s:%d: an interrupt in words of its own, not errInterrupted: %s", f.Path, i+1, strings.TrimSpace(line))
			}
		}
	}
	if code := failErr(fmt.Errorf("%w: nothing copied", errInterrupted)); code != 130 {
		t.Errorf("an interrupt exits %d", code)
	}
}

// noInodeSince is the environment of a run on a disk with no free inode from the moment the file
// since is there (the run step's FAKE_FAIL_ONCE: the step that fails is the one that filled it):
// whatever needs a new inode fails from then on, a new file (touch) as a new link (ln), where
// markFailing fails the failed mark's touch alone; a rename still goes (mv), as on such a disk.
func noInodeSince(t *testing.T, s *syncSetup, since string) []string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	for name, real := range map[string]string{"touch": "/usr/bin/touch", "ln": "/bin/ln"} {
		write(t, filepath.Join(bin, name), "#!/bin/sh\nif [ -e "+remote.Quote(since)+" ]; then echo \""+name+": cannot create: No space left on device\" >&2; exit 1; fi\nexec "+real+" \"$@\"\n", 0o755)
	}
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			return []string{"PATH=" + bin + ":" + p, "FAKE_FAIL_ONCE=" + since}
		}
	}
	return nil
}

// A release whose run step failed on a disk with no free inode is marked failed by its spare's
// rename, and where current cannot go back either (make_current's link needs an inode), its
// activating mark names it again and it is left cut off past its switch, said: --status names the
// cut and what finishes it, and the release that finishes it never makes the failed one a
// rollback's target. Either end is one a reader can act on: the release before current again, or
// the cut named.
func TestNoInodeLeftPastTheSwitchNamesTheCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	good := s.current("prod")
	out, code := s.run(noInodeSince(t, s, filepath.Join(t.TempDir(), "failed-once")), "@prod", "--release")
	now := s.current("prod")
	base := filepath.Join(s.root, "shop", "prod")
	mark := readString(filepath.Join(base, remote.ActivatingFile))
	if code == 0 || !strings.Contains(out, "No space left on device") {
		t.Fatalf("a release whose run step failed on a disk with no free inode (%d), current %s (was %s), mark %q:\n%s", code, now, good, mark, out)
	}
	status, _ := s.run(nil, "@prod", "--status")
	releases, _ := s.run(nil, "@prod", "--releases")
	if now != good && !strings.Contains(status, "cut off") {
		t.Errorf("a release whose run step failed on a disk with no free inode: current is %s, the failed release (failed mark there: %v), never back to %s, the activating mark %q, and --status names no cut:\n%s\n--releases:\n%s\nthe release's output:\n%s",
			now, fileExists(filepath.Join(base, now, remote.FailedFile)), good, mark, status, releases, out)
	}
}

// The spare's creation at an activation's fetch goes on without it when it cannot be made (in a
// subshell: in dash a failed redirection on ':' ends the shell, its '|| true' never run), the
// mark then made by touch: here a rollback whose target's spare is a directory.
func TestSpareNotMadeGoesOn(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	s.releaseProd(nil)
	target := s.current("prod")
	s.releaseProd(nil)
	spare := filepath.Join(s.root, "shop", "prod", target, remote.FailedSpareFile)
	if err := os.Remove(spare); err != nil {
		t.Fatalf("the uploaded release's spare: %v", err)
	}
	if err := os.Mkdir(spare, 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@prod", "--rollback", "--yes")
	if code != 0 || s.current("prod") != target {
		t.Errorf("a rollback whose target's spare cannot be made (%d), current %s, want %s: the spare is a spare, and its creation's `|| true` goes on without it:\n%s", code, s.current("prod"), target, out)
	}
}
