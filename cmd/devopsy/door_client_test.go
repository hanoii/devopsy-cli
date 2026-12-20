package main

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Every ask of the door is bounded, its wait for the answer ended at its within (doorAnswered,
// doorAnswer): only doorAnswered, doorAsked (an ask for a line, askActivity) and the hand-over
// (doorHandOver), which becomes the command it runs and waits as long as the operator's
// command, start the door (doorCommand). An ask
// started anywhere else would wait as long as the door, which waits on locks a project user's
// own requests hold.
func TestDoorAsksAreBounded(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok {
						if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "doorCommand" {
							starts++
							if fn.Name.Name != "doorAnswered" && fn.Name.Name != "doorAsked" && fn.Name.Name != "doorHandOver" {
								t.Errorf("%s: %s starts the door itself, not through doorAnswered or doorAsked", fset.Position(c.Pos()), fn.Name.Name)
							}
						}
					}
					return true
				})
			}
		}
	}
	if starts != 3 {
		t.Errorf("the door started in %d places, want doorAnswered, doorAsked and doorHandOver", starts)
	}
}

// An ask's door runs in the caller's process group (doorAnswered), so what ends the caller's
// group (a Ctrl-C at its terminal, a session's watcher ending a cut release) reaches sudo and
// the door, and a release cut while its judge waits on a vet leaves no door running on it
// (--check-start, TestDoorCutReleaseEndsItsVet end to end).
func TestDoorAskPassesTheCallersEndOn(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	bin, real := filepath.Join(dir, "bin"), filepath.Join(dir, "real")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	started, ended, reaped := filepath.Join(dir, "started"), filepath.Join(dir, "ended"), filepath.Join(dir, "reaped")
	// The door ends once its caller was reaped, as a real one ends what it runs (a vet) first:
	// the caller then ends by its own SIGTERM whichever member of the group the signal reaches
	// first. macOS signals a group's members one at a time, and a door that exited at once
	// had the caller exit 1 on its failure before the caller's own signal came.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+"trap 'echo $$ >"+ended+"; waitFor "+reaped+" 10; exit 143' TERM\ntouch "+started+"\nsleep 60 &\nwait\n", 0o755)
	write(t, filepath.Join(real, "docker"), "#!/bin/sh\necho '{\"name\":\"project\",\"services\":{}}'\n", 0o755)
	c := exec.Command(binary, "--check-start")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Dir = project
	c.Env = []string{"PATH=" + bin + ":" + real + ":/usr/bin:/bin", "HOME=" + dir, "DEVOPSY_HOME=" + t.TempDir()}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill() })
	waitFile(t, started, "the door", startWait, func() string { return "" })
	// As the watcher ends a cut release's script: its group.
	if err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := c.Wait()
	write(t, reaped, "", 0o644)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Errorf("the caller did not end by its SIGTERM: %v", err)
	}
	for start := time.Now(); !fileExists(ended); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the door never got its group's SIGTERM")
		}
	}
}

// A read as a project user (--door-read) runs in a session of its own: in the caller's, its
// process, which that project user can trace, would have the caller's terminal as its
// controlling one, an admin's under --server-info, to read and to type into.
func TestDoorReadRunsInASessionOfItsOwn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	fake := filepath.Join(dir, "sudo")
	write(t, fake, "#!/bin/sh\necho $$ >"+pidFile+".tmp && mv "+pidFile+".tmp "+pidFile+"\nexec sleep 30\n", 0o755)
	c := doorRead("devopsy-shop", "environments", "/srv/shop")
	// The fake in sudo's place: where no sudo is on PATH, exec.Command recorded its lookup.
	c.Path, c.Args[0], c.Err = fake, fake, nil
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	var pid int
	for deadline := time.Now().Add(startWait); pid == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
	}
	if pid == 0 {
		t.Fatal("the read never started")
	}
	mine, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if sid, err := unix.Getsid(pid); err != nil || sid == mine {
		t.Errorf("a read as a project user runs in the caller's session %d (%d, %v)", mine, sid, err)
	}
}

// --door, --door-read and --authorized-keys are answered before anything loads a project or
// reads the environment: every word there is a project user's, or anyone's for sshd, on the
// deploy user's rights. In a directory whose project does not load, each still answers; and
// the door reads who asks from SUDO_USER and what it may from the deploy user's own config,
// never one the caller's environment names (DEVOPSY_HOME), which would grant itself.
func TestDoorIsAnsweredBeforeAnyProject(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: [not, a, name\n", 0o644)
	if out, code := runDevopsy(t, project, nil, "--env"); code == 0 || !strings.Contains(out, "config.yaml") {
		t.Fatalf("the control: the project loads (%d):\n%s", code, out)
	}
	// A config of the caller's that names it a project user, which the server's devopsy
	// reads as such (the control), with keys of its own beside it, and a sync's key, which
	// sshd is given after them.
	const who = "devopsy-grant"
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop"
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "door:\n  space: "+t.TempDir()+"\n  users:\n    "+who+": {project: grant}\n", 0o644)
	write(t, filepath.Join(home, "door", "keys", who), "# a comment\n"+key+"\n", 0o600)
	syncKey := `restrict,command="/usr/local/bin/devopsy --sync-child 1762600000.0a1b2c /srv/x vm2:x" ` + strings.TrimSuffix(key, "op@laptop") + "devopsy-sync-1762600000.0a1b2c"
	write(t, filepath.Join(home, "door", "sync-keys", who), syncKey+"\n", 0o600)
	caller := []string{"DEVOPSY_HOME=" + home, "XDG_CONFIG_HOME=" + home, "SUDO_USER=" + who}
	if out, code := runDevopsy(t, t.TempDir(), caller, "--project-users-step", "list"); code != 0 || !strings.Contains(out, who+"  project grant") {
		t.Fatalf("the control: that config names %s a project user (%d):\n%s", who, code, out)
	}
	out, code := runDevopsy(t, project, caller, doorFlag, "request", "/nonexistent", "ps")
	if code != doorNotHere || !strings.Contains(out, "refused: "+who+" is not a project user here") {
		t.Errorf("the door, asked with a config of the caller's (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, project, caller, doorReadFlag, "isdir", project); code != 0 {
		t.Errorf("a read as a project user, in a project that does not load (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, project, caller, authorizedKeysFlag, who); code != 0 || out != key+"\n"+syncKey+"\n" {
		t.Errorf("sshd's question, in a project that does not load (%d):\n%s", code, out)
	}
}

// Who the socket lets in has no door: found as `docker`, devopsy hands the command to the
// real one as it is, for the deploy user and for a project an admin put in the docker group,
// with no token (the fake docker's proofKept). So does the deploy user its record names with
// the socket gone (Docker down): the door is its own, and the real docker says Docker is down.
// Anyone else's goes to the door through sudo, as the binary's owner, with nothing run here, the
// session's token set for sudo to keep.
func TestDockerHasNoDoorForWhoReachesTheSocket(t *testing.T) {
	t.Parallel()
	link, log := t.TempDir(), filepath.Join(t.TempDir(), "sudo.log")
	if err := os.Symlink(binary, filepath.Join(link, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(link, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$@\" \"${"+remote.ProofEnv+"-none}\" >"+log+"\n", 0o755)
	home := t.TempDir()
	run := func(env ...string) (string, int) {
		t.Helper()
		c := exec.Command(filepath.Join(link, "docker"), "ps", "-a")
		c.Env = append([]string{"PATH=" + link + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.ProofEnv + "=" + proofToken}, env...)
		out, err := c.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), code
	}
	if out, code := run("DOCKER_HOST=unix:///run/user/1000/docker.sock"); code != 0 || !strings.HasPrefix(out, "[ps][-a]\n") || fileExists(log) {
		t.Errorf("with a Docker of its own (%d), sudo asked %v:\n%s", code, fileExists(log), out)
	}
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches " + dockerSocket + ": it has no door here")
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	out, code := run()
	// sudo runs this binary by its own path, which add names in sudo's rules, never a devopsy
	// PATH finds first (fakeBin's, here).
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"-n", "-u", me.Username, "-g", remote.DoorRunGroup, self, doorFlag, "request", filepath.Join(home, ".docker", "config.json"), "ps", "-a", proofToken}, "\n") + "\n"
	if got := readString(log); code != 0 || got != want || strings.Contains(out, "[ps]") {
		t.Errorf("with no socket (%d), sudo was asked:\n%s\nwant:\n%s\nand docker said:\n%s", code, got, want, out)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	h := recordAt(t, me.Username+"\n")
	write(t, h.path("/etc/passwd"), loginLine(me.Username), 0o644)
	if out, code := run(remote.HostRootEnv + "=" + h.root); code != 0 || !strings.HasPrefix(out, "[ps][-a]\n") || fileExists(log) {
		t.Errorf("as the deploy user with no socket (%d), sudo asked %v:\n%s", code, fileExists(log), out)
	}
}

// A compose command the session's devopsy runs for a project user reaches the door with the
// session's token: `docker` is then devopsy itself, the door's client, whose lines and the door's
// are devopsy's own in the session. A script's docker gets the token where it is the client
// (image_lock), and a client handed it passes it on to sudo (TestDockerHasNoDoorForWhoReachesTheSocket).
func TestComposeThroughTheDoorKeepsTheSessionsToken(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches " + dockerSocket + ": it has no door here")
	}
	link, log := t.TempDir(), filepath.Join(t.TempDir(), "sudo.log")
	if err := os.Symlink(binary, filepath.Join(link, "docker")); err != nil {
		t.Fatal(err)
	}
	// The token sudo was asked with, then its words: one line a call.
	write(t, filepath.Join(link, "sudo"), "#!/bin/sh\nprintf '%s %s\\n' \"${"+remote.ProofEnv+"-none}\" \"$*\" >>"+remote.Quote(log)+"\n", 0o755)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	out, code := runDevopsy(t, root, []string{"PATH=" + link + ":" + fakeBin(t) + ":/usr/bin:/bin", remote.ProofEnv + "=" + proofToken}, "ps")
	asked := ""
	for _, l := range strings.Split(readString(log), "\n") {
		if strings.Contains(l, " "+doorFlag+" compose ") {
			asked = l
		}
	}
	if asked == "" {
		t.Fatalf("the compose command did not reach the door (%d):\n%s\nsudo was asked:\n%s", code, out, readString(log))
	}
	if token, _, _ := strings.Cut(asked, " "); token != proofToken {
		t.Errorf("the door was asked a session's compose command with the token %q, want the session's:\n%s", token, asked)
	}
}

// The door's client hands the door the invocation's id in sudo's environment (withOp), which
// the door's rule keeps (doorKept) for its lines: its session's, else its own, made before the
// docker name's dispatch, so a compose word typed with no session has one too.
func TestDoorClientHandsTheInvocationsID(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches " + dockerSocket + ": it has no door here")
	}
	link, log := t.TempDir(), filepath.Join(t.TempDir(), "sudo.log")
	if err := os.Symlink(binary, filepath.Join(link, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(link, "sudo"), "#!/bin/sh\nprintf '%s %s\\n' \"${"+remote.OpEnv+"-none}\" \"$*\" >>"+remote.Quote(log)+"\n", 0o755)
	for _, session := range []string{"", "1764597611.3fa2c1"} {
		write(t, log, "", 0o644)
		env := []string{"PATH=" + link + ":/usr/bin:/bin"}
		if session != "" {
			env = append(env, remote.OpEnv+"="+session)
		}
		cmd := exec.Command(filepath.Join(link, "docker"), "rm", "web")
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		op, _, _ := strings.Cut(readString(log), " ")
		if !remote.SyncIDPattern.MatchString(op) || session != "" && op != session {
			t.Errorf("the session's id %q: the door was asked with %q:\n%s%s", session, op, readString(log), out)
		}
	}
}

// A project user's docker compose hands the door only the verb and what follows it, so a
// global flag of compose's that changes what the command does (--dry-run, which would take a
// project down for real, or one compose adds later) is refused, never dropped; one that
// changes what renders goes to the render, its = form too.
func TestDoorClientDropsNoGlobalFlag(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	dir := t.TempDir()
	bin, realBin, asked := filepath.Join(dir, "bin"), filepath.Join(dir, "real"), filepath.Join(dir, "asked")
	write(t, filepath.Join(realBin, "docker"), "#!/bin/sh\necho '{\"name\":\"shop-prod\",\"services\":{}}'\n", 0o755)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+asked+"\n", 0o755)
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"compose", "--dry-run", "-p", "shop-prod", "down", "-v"},
		{"compose", "--dry-run", "up", "-d"},
		{"compose", "--dry-run=true", "up", "-d"},
		{"compose", "--no-such-flag", "up", "-d"},
	} {
		os.Remove(asked)
		cmd := exec.Command(filepath.Join(bin, "docker"), args...)
		cmd.Env = []string{"PATH=" + bin + ":" + realBin + ":/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir}
		cmd.Dir = dir
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(asked)
		if strings.Contains(string(got), "--door") || !strings.Contains(string(out), "not taken for a project user") {
			t.Errorf("docker %s asks the door for the real thing:\n%s%s", strings.Join(args, " "), got, out)
		}
	}
	// The control: without the flag, the same command reaches the door.
	os.Remove(asked)
	cmd := exec.Command(filepath.Join(bin, "docker"), "compose", "-p", "shop-prod", "down", "-v")
	cmd.Env = []string{"PATH=" + bin + ":" + realBin + ":/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir}
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput()
	if got, _ := os.ReadFile(asked); !strings.Contains(string(got), "--door down shop-prod -v") {
		t.Fatalf("the control: a down by name did not reach the door:\n%s%s", got, out)
	}
	os.Remove(asked)
	cmd = exec.Command(filepath.Join(bin, "docker"), "compose", "--project-name=shop-prod", "--compatibility", "ps")
	cmd.Env = []string{"PATH=" + bin + ":" + realBin + ":/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir}
	cmd.Dir = dir
	out, _ = cmd.CombinedOutput()
	if got, _ := os.ReadFile(asked); !strings.Contains(string(got), "--door compose ") || !strings.HasSuffix(strings.TrimSpace(string(got)), " ps") {
		t.Errorf("a render's flags, one in its = form, did not reach the door:\n%s%s", got, out)
	}
}

// A render that a sudo which ran and refused left goes at the next render, an hour old: it
// holds the project's variables. A newer one, another's or another file stays.
func TestSweepRenders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	for name, age := range map[string]time.Duration{"devopsy-door-old": 2 * time.Hour, "devopsy-door-new": time.Minute, "other-old": 2 * time.Hour} {
		write(t, filepath.Join(dir, name), "{}\n", 0o600)
		if err := os.Chtimes(filepath.Join(dir, name), now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	sweepRenders(dir, now)
	for name, kept := range map[string]bool{"devopsy-door-old": false, "devopsy-door-new": true, "other-old": true} {
		if fileExists(filepath.Join(dir, name)) != kept {
			t.Errorf("%s: kept %v", name, !kept)
		}
	}
}

// A project user's compose and devopsy's own ask for compose's own help only by -h or --help
// among compose's flags, the verb's or the global ones before it, never as a flag's value
// (build --build-arg --help, -p --help): past exec's or run's service they are the service's
// command's (`exec web df -h`), which goes to the door like any command.
func TestComposeHelpIsComposesOwn(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]bool{
		"up --help": true, "up -d web -h": true, "exec --help": true, "exec -T -h web sh": true,
		"exec -T web df -h": false, "run --rm web drush --help": false, "exec -u 10001 web ls --help": false,
		"exec -e A=-h web true": false, "run -u root --help": true, "run -u root web ls --help": false, "logs -f": false, "": false,
	} {
		if got := composeAsksHelp(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
	// Compose's own flags before the verb, as devopsy's plans and a project user's compose
	// give them.
	for args, want := range map[string]bool{
		"-f a.yaml -p shop up --help": true, "--help": true, "-p shop -h": true, "--profile x exec web df -h": false,
		"-f a.yaml -p shop exec -T web grep -h x": false, "--ansi never run --rm web echo --help": false, "-f a.yaml ps": false,
		"build --build-arg --help web": false, "-p --help up": false, "-pshop up -h": true, "exec -Tu --help web sh": false,
		"up -d=t --no-attach --help": false,
	} {
		if got := composeAsksHelp(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

// A -h or --help past exec's or run's service is that command's (`exec web df -h`, `run web
// drush --help`): the client sends it to the door like any command, never to the real docker,
// which has no socket for a project user.
func TestDoorClientKeepsACommandsOwnHelpFlag(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	for _, args := range [][]string{
		{"compose", "exec", "-T", "web", "df", "-h"},
		{"compose", "run", "--rm", "web", "drush", "--help"},
	} {
		door, real, out := run(nil, args...)
		want := " " + strings.Join(args[1:], " ")
		if !strings.Contains(door, "--door compose ") || !strings.HasSuffix(door, want) || real != "" {
			t.Errorf("docker %s: the door was asked %q and the real docker %q, the command's own flag taken for compose's help:\n%s", strings.Join(args, " "), door, real, out)
		}
	}
	// The control: the same command without the flag reaches the door, and compose's own help,
	// before the service, the real docker.
	if door, real, out := run(nil, "compose", "exec", "-T", "web", "df"); !strings.HasSuffix(door, " exec -T web df") || real != "" {
		t.Fatalf("the control: a plain exec did not reach the door: %q, %q\n%s", door, real, out)
	}
	if door, real, out := run(nil, "compose", "exec", "--help"); door != "" || !strings.Contains(real, "compose exec --help") {
		t.Fatalf("the control: compose's own help did not go to the real docker: %q, %q\n%s", door, real, out)
	}
}

// fakeDoorClient is a project user's docker, devopsy as the door's client, with a sudo that
// records what the door was asked and a real docker that renders an empty project, or
// FAKE_RENDER when set, and records any other call, one that went past the door: run runs it
// with env added to its own and gives both records and what it said.
func fakeDoorClient(t *testing.T) func(env []string, args ...string) (door, real, out string) {
	t.Helper()
	dir := t.TempDir()
	bin, realBin := filepath.Join(dir, "bin"), filepath.Join(dir, "real")
	asked, direct := filepath.Join(dir, "asked"), filepath.Join(dir, "direct")
	write(t, filepath.Join(realBin, "docker"), "#!/bin/sh\ncase \" $* \" in *' config '*) if [ -n \"${FAKE_RENDER:-}\" ]; then printf '%s\\n' \"$FAKE_RENDER\"; else echo '{\"name\":\"shop-prod\",\"services\":{}}'; fi;; *) printf '%s\\n' \"$*\" >>"+direct+";; esac\n", 0o755)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+asked+"\n", 0o755)
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	return func(env []string, args ...string) (string, string, string) {
		os.Remove(asked)
		os.Remove(direct)
		cmd := exec.Command(filepath.Join(bin, "docker"), args...)
		cmd.Env = append([]string{"PATH=" + bin + ":" + realBin + ":/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir}, env...)
		cmd.Dir = dir
		o, _ := cmd.CombinedOutput()
		a, _ := os.ReadFile(asked)
		d, _ := os.ReadFile(direct)
		return strings.TrimSpace(string(a)), strings.TrimSpace(string(d)), string(o)
	}
}

// A variable exec or run names alone (-e NAME, --env NAME) takes its value from the caller's
// environment, as compose's does, a project command's export included: the client keeps the
// name alone and hands the door its value in the rendered file (door.EnvValuesKey), never on a
// command line, and drops a NAME the caller has not set, which compose would pass no value
// for. Compose behind the door runs in the door's environment, which has none of the caller's.
// Past the service the words are its command's, never changed.
func TestDoorClientGivesANamedVariableItsValue(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	env := []string{"FOO=a b", "EMPTY="}
	for _, tt := range []struct {
		args, want string
		values     map[string]string
	}{
		{"run --rm --no-deps -T -e FOO web jq -e FOO", " run --rm --no-deps -T -e FOO web jq -e FOO", map[string]string{"FOO": "a b"}},
		{"exec --env FOO -e=EMPTY --env=FOO web sh", " exec --env FOO -e=EMPTY --env=FOO web sh", map[string]string{"FOO": "a b", "EMPTY": ""}},
		{"run -e UNSET --env=UNSET -e X=1 web true", " run -e X=1 web true", nil},
		{"exec -u 10001 -e FOO=given web env", " exec -u 10001 -e FOO=given web env", nil},
	} {
		door, real, out := run(env, append([]string{"compose"}, strings.Fields(tt.args)...)...)
		if !strings.Contains(door, "--door compose ") || !strings.HasSuffix(door, tt.want) || real != "" {
			t.Errorf("docker compose %s: the door was asked %q, want it to end %q (real docker %q):\n%s", tt.args, door, tt.want, real, out)
			continue
		}
		if got := handedValues(t, door); !maps.Equal(got, tt.values) {
			t.Errorf("docker compose %s: the door was handed the values %q, want %q", tt.args, got, tt.values)
		}
	}
}

// handedValues are the values a compose request asked of the door (the line its sudo was
// asked) hands over in its rendered file, nil for none.
func handedValues(t *testing.T, asked string) map[string]string {
	t.Helper()
	_, after, _ := strings.Cut(asked, " "+doorFlag+" compose ")
	words := strings.Fields(after)
	data, err := os.ReadFile(words[1])
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]json.RawMessage
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("the rendered file %s: %v", words[1], err)
	}
	raw, ok := file[door.EnvValuesKey]
	if !ok {
		return nil
	}
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatalf("the rendered file %s: its %s: %v", words[1], door.EnvValuesKey, err)
	}
	return values
}

// The values handed over are the client's alone: a project's compose file may hold a top-level
// x-devopsy-env of its own (an anchor), which compose's render keeps as it keeps every x- key,
// and the door is handed no value but those of the variables the command names alone, none for
// a command naming none, under a key compose never renders (door.EnvValuesKey).
func TestDoorClientHandsNoValuesOfTheProjects(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	// As compose 5.5 renders `x-devopsy-env: &devopsy-env {APP_ENV: prod}` used by a service:
	// a key of the project's own, never the door's.
	render := []string{`FAKE_RENDER={"name":"shop-prod","x-devopsy-env":{"APP_ENV":"prod"},"services":{"web":{"image":"busybox:1.37","environment":{"APP_ENV":"prod"}}}}`}
	for _, args := range []string{"up -d", "ps", "run --rm -e APP_ENV web true"} {
		door, real, out := run(render, append([]string{"compose"}, strings.Fields(args)...)...)
		if !strings.Contains(door, "--door compose ") || real != "" {
			t.Errorf("docker compose %s: the door was not asked (asked %q, real docker %q):\n%s", args, door, real, out)
			continue
		}
		if got := handedValues(t, door); len(got) != 0 {
			t.Errorf("docker compose %s, which names no variable it has a value for: the door was handed %q", args, got)
		}
	}
	// The control: a variable the command names alone is handed over, the project's key or not.
	door, _, out := run(append(render, "FOO=a b"), "compose", "run", "--rm", "-e", "FOO", "web", "true")
	if got := handedValues(t, door); !maps.Equal(got, map[string]string{"FOO": "a b"}) {
		t.Fatalf("the control: run -e FOO was handed %q, not FOO's value:\n%s", got, out)
	}
}

// Only exec and run have -e and --env: any other verb's -e=NAME or --env=NAME is no flag of
// compose's, which refuses the command for it, so the client hands the word on as typed and
// the door refuses it too. Read as a variable, an unset NAME would be dropped and the door run
// the command without it (`down -e=NAME -v` taking the volumes down), and a set one would put
// its value in the door's refusal.
func TestDoorClientLeavesAVerbWithoutEnvItsWords(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	for _, args := range []string{
		"up -d --env=UNSET",
		"down -e=UNSET -v",
		"up -e=FOO -d",
		"logs --env=FOO web",
	} {
		door, real, out := run([]string{"FOO=a b"}, append([]string{"compose"}, strings.Fields(args)...)...)
		if !strings.Contains(door, "--door compose ") || !strings.HasSuffix(door, " "+args) || real != "" {
			t.Errorf("docker compose %s: the door was asked %q, want it to end %q (real docker %q):\n%s", args, door, " "+args, real, out)
		}
	}
}

// A variable exec or run names alone takes the value compose would give it: compose resolves
// one in its project's environment, which is its own environment and then its files of
// variables (--env-file, else the .env of its project directory), as its render reads them
// (composeEnvironment).
func TestDoorClientGivesANamedVariableItsValueFromAFileOfVariables(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "other.env"), "IN_FILE=from-file\n", 0o644)
	write(t, filepath.Join(dir, ".env"), "IN_DOTENV=from-dotenv\n", 0o644)
	for args, want := range map[string]string{
		"--env-file " + filepath.Join(dir, "other.env") + " run -e IN_FILE web true": "IN_FILE=from-file",
		"--project-directory " + dir + " exec --env=IN_DOTENV web true":              "IN_DOTENV=from-dotenv",
	} {
		door, real, out := run(nil, append([]string{"compose"}, strings.Fields(args)...)...)
		k, v, _ := strings.Cut(want, "=")
		if got := handedValues(t, door); !strings.Contains(door, "--door compose ") || real != "" || !maps.Equal(got, map[string]string{k: v}) {
			t.Errorf("docker compose %s: the door was asked %q with the values %q, want %s (real docker %q):\n%s", args, door, got, want, real, out)
		}
	}
	// The control: the caller's environment wins over the file, as compose's does.
	door, _, out := run([]string{"IN_FILE=from-the-caller"}, "compose", "--env-file", filepath.Join(dir, "other.env"), "run", "-e", "IN_FILE", "web", "true")
	if got := handedValues(t, door); got["IN_FILE"] != "from-the-caller" {
		t.Fatalf("the control: the caller's own value was not handed on: %q\n%s", door, out)
	}
}

// The door runs the profiles compose would: --profile's, else COMPOSE_PROFILES in compose's
// project environment, the caller's own first, then the .env of its project directory, its
// names trimmed and an empty one dropped (compose's WithDefaultProfiles), all checked against
// compose 5.5 by `docker compose config --services`.
func TestDoorClientTakesTheProfilesComposeDoes(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dir, ".env"), "COMPOSE_PROFILES=\" p1 , ,p2\"\n", 0o644)
	for _, c := range []struct {
		env  []string
		args string
		want string
	}{
		{nil, "up -d", "p1,p2"},
		{[]string{"COMPOSE_PROFILES=p3"}, "up -d", "p3"},
		{[]string{"COMPOSE_PROFILES=p3"}, "--profile p4 up -d", "p4"},
		{nil, "--profile p4 --profile=p5 up -d", "p4,p5"},
	} {
		door, real, out := run(c.env, append([]string{"compose", "--project-directory", dir}, strings.Fields(c.args)...)...)
		// The door's words: --door compose <config> <file> <profiles> <directory> <verb>...
		_, ask, ok := strings.Cut(door, "--door compose ")
		words := strings.Split(ask, " ")
		if !ok || real != "" || len(words) < 4 || words[2] != c.want {
			t.Errorf("%q docker compose %s: the door was asked %q, want the profiles %q (real docker %q):\n%s", c.env, c.args, door, c.want, real, out)
		}
	}
}

// Compose takes a --profile's value as one name, its commas included: --profile p4,p5 is the
// one profile "p4,p5", which takes neither p4's services nor p5's (only COMPOSE_PROFILES is a
// list), checked against compose 5.5 by `docker compose --profile a,b config --services`.
// The door's list of profiles is split at commas (profileArgs), so the client refuses the name.
func TestDoorClientHandsAProfileWithACommaAsOneName(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	// The profiles the door would run, as it splits its word: --door compose <config> <file>
	// <profiles> <directory> <verb>...; none when the door was not asked.
	handed := func(args ...string) (names []string, door string) {
		door, _, _ = run(nil, append([]string{"compose"}, args...)...)
		if _, ask, ok := strings.Cut(door, "--door compose "); ok {
			if words := strings.Split(ask, " "); len(words) > 2 {
				names = strings.Split(words[2], ",")
			}
		}
		return names, door
	}
	if names, door := handed("--profile", "p4,p5", "up", "-d"); slices.Contains(names, "p4") || slices.Contains(names, "p5") {
		t.Errorf("docker compose --profile p4,p5 up -d: the door runs the profiles %q, which compose takes neither of: %q", names, door)
	}
	// The control: each name given by a --profile of its own is handed on.
	if names, door := handed("--profile", "p4", "--profile", "p5", "up", "-d"); !slices.Equal(names, []string{"p4", "p5"}) {
		t.Fatalf("the control: docker compose --profile p4 --profile p5 up -d handed the door %q: %q", names, door)
	}
}

// An environment of compose's that does not load (here a .env that is no file of variables)
// fails only what needs it: compose's version and a whole project's down by its name, which
// render nothing, run as before; an up is asked with the profiles of the client's own
// environment, names trimmed as any (compose's own render then fails for the same .env, which
// the fake's here does not); and a variable run names alone, whose value is in that
// environment, fails with words, nothing asked.
func TestDoorClientAsksWithoutAnEnvironmentThatDoesNotLoad(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dir, ".env"), "not a file of variables\n", 0o644)
	env := []string{"COMPOSE_PROFILES= p3 ,", "FOO=1"}
	in := []string{"compose", "--project-directory", dir}
	if door, real, out := run(env, append(in, "version")...); door != "" || real != strings.Join(append(in, "version"), " ") {
		t.Errorf("docker compose version: the door was asked %q and the real docker %q:\n%s", door, real, out)
	}
	if door, real, out := run(env, append(in, "-p", "shop-prod", "down")...); !strings.HasSuffix(door, " "+doorFlag+" down shop-prod") || real != "" {
		t.Errorf("docker compose -p shop-prod down: the door was asked %q (real docker %q):\n%s", door, real, out)
	}
	door, real, out := run(env, append(in, "up", "-d")...)
	_, ask, ok := strings.Cut(door, " "+doorFlag+" compose ")
	if words := strings.Split(ask, " "); !ok || real != "" || len(words) < 4 || words[2] != "p3" {
		t.Errorf("docker compose up -d: the door was asked %q, want the profiles %q (real docker %q):\n%s", door, "p3", real, out)
	}
	// The control: the environment did not load, so what needs a value from it fails.
	if door, real, out := run(env, append(in, "run", "-e", "FOO", "web", "true")...); door != "" || real != "" || out == "" {
		t.Fatalf("the control: docker compose run -e FOO with a .env that does not load asked the door %q, the real docker %q, and said:\n%s", door, real, out)
	}
}

// A variable exec or run names alone takes its value from the file of variables compose itself
// reads, which compose 5.5 chooses after it found its compose file (toProjectOptions applies
// WithEnvFiles and WithDotEnv again after WithConfigFileEnv and WithDefaultConfigPath): the .env
// beside a compose file COMPOSE_FILE names, or one a parent directory holds, and with
// COMPOSE_ENV_FILES set empty the project directory's .env, since compose splits it dropping
// empty names (strings.FieldsFunc). Both checked against compose 5.5 by `config --environment`.
func TestDoorClientFindsTheFileOfVariablesComposeReads(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dir, ".env"), "IN_DOTENV=from-dotenv\n", 0o644)
	for _, tt := range []struct {
		env  []string
		args string
	}{
		{[]string{"COMPOSE_FILE=" + filepath.Join(dir, "compose.yaml")}, "run -e IN_DOTENV web true"},
		{[]string{"COMPOSE_ENV_FILES="}, "--project-directory " + dir + " run -e IN_DOTENV web true"},
	} {
		door, real, out := run(tt.env, append([]string{"compose"}, strings.Fields(tt.args)...)...)
		if !strings.Contains(door, "--door compose ") || real != "" {
			t.Errorf("%q docker compose %s: the door was not asked (asked %q, real docker %q):\n%s", tt.env, tt.args, door, real, out)
			continue
		}
		if got := handedValues(t, door); !maps.Equal(got, map[string]string{"IN_DOTENV": "from-dotenv"}) {
			t.Errorf("%q docker compose %s: the door was handed %q, compose's own value IN_DOTENV=from-dotenv", tt.env, tt.args, got)
		}
	}
	// The control: with the file named, the client finds the value.
	door, _, out := run(nil, "compose", "--env-file", filepath.Join(dir, ".env"), "run", "-e", "IN_DOTENV", "web", "true")
	if !strings.Contains(door, "--door compose ") || handedValues(t, door)["IN_DOTENV"] != "from-dotenv" {
		t.Fatalf("the control: the value of a file named was not handed on: %q\n%s", door, out)
	}
}

// Everything the client says while it finds a named variable's value is devopsy's own line
// (internal/report), as everything devopsy says is: it loads compose's project environment
// with compose's own library (composeEnvironment), which says what it finds through logrus (a
// project directory with two compose files, a .env it may not read), and compose says the
// same once more when it renders.
func TestDoorClientSaysOnlyItsOwnLinesFindingAVariable(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	for _, name := range []string{"compose.yaml", "docker-compose.yml"} {
		write(t, filepath.Join(dir, name), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	}
	door, real, out := run([]string{"FOO=a b"}, "compose", "--project-directory", dir, "run", "-e", "FOO", "web", "true")
	// The control: the client found the value, so it loaded the project's environment there.
	if !strings.Contains(door, "--door compose ") || real != "" || handedValues(t, door)["FOO"] != "a b" {
		t.Fatalf("the control: the door was not handed FOO (asked %q, real docker %q):\n%s", door, real, out)
	}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line != "" && !strings.HasPrefix(line, report.Prefix) {
			t.Errorf("the client said a line that is not devopsy's own: %s", line)
		}
	}
}

// A named variable takes the value compose gives it where compose's loading does more than
// read its files in order: compose 5.5 sets PWD from where it runs when its caller has none (a
// unit, a cron line, `env -i`) before it reads a file of variables, so `HERE=${PWD}` there is
// the directory (checked against compose 5.5 by `env -i PATH=... HOME=... docker compose config
// --environment`).
func TestDoorClientReadsAFileOfVariablesAsComposeDoes(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	run := fakeDoorClient(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	// The client runs in its HOME (fakeDoorClient), with no PWD in its environment.
	write(t, filepath.Join(dir, ".env"), "HERE=${PWD}\nRUNS_IN=${HOME}\n", 0o644)
	door, real, out := run(nil, "compose", "--project-directory", dir, "run", "-e", "HERE", "-e", "RUNS_IN", "web", "true")
	got := handedValues(t, door)
	// The control: the file is read, and a variable the caller has set is found in it.
	if !strings.Contains(door, "--door compose ") || real != "" || got["RUNS_IN"] == "" {
		t.Fatalf("the control: the door was not handed RUNS_IN (asked %q, real docker %q):\n%s", door, real, out)
	}
	// One directory, whichever of its names each side read (a temporary directory behind a link).
	here, _ := filepath.EvalSymlinks(got["HERE"])
	if runsIn, _ := filepath.EvalSymlinks(got["RUNS_IN"]); here != runsIn {
		t.Errorf("the door was handed HERE=%q, where compose gives the directory it runs in, %s", got["HERE"], got["RUNS_IN"])
	}
}

// The client and the door together read exec's and run's words as compose does: of every
// command line of up to four of these words, each one the door takes from the client
// (composeEnvNamed, then door.CheckVerb) gives compose behind the door the variables compose
// would have given the caller (a variable named alone its value, none when the caller has not
// set it), none left for the door's environment to fill, and the same service, command and
// other flags. Three readers walk these words (the client's cli.ReadCompose, the door's CheckVerb
// and compose's pflag), and one that placed the service elsewhere would have the client change
// a word of the container's command, or the door pass a flag compose reads otherwise.
func TestDoorTakesARunsWordsAsComposeReadsThem(t *testing.T) {
	t.Parallel()
	environ := []string{"FOO=a b"}
	words := []string{"-e", "--env", "-e=FOO", "--env=UNSET", "-T", "-w", "FOO", "UNSET", "web", "--", "-eFOO", "-Te", "-e=", "A=1", "-", ""}
	taken, changed := 0, 0
	// resolved is a reading's variables as compose gives them, a name alone looked up.
	resolved := func(envs []string, lookup func(string) (string, bool)) []string {
		var out []string
		for _, e := range envs {
			if v, set := lookup(e); strings.Contains(e, "=") {
				out = append(out, e)
			} else if set {
				out = append(out, e+"="+v)
			}
		}
		return out
	}
	check := func(argv []string) {
		handed, values := composeEnvNamed(argv, func(k string) (string, bool) { return envLookup(environ, k) })
		if (door.Policy{EnvValues: values}).CheckVerb(handed) != nil {
			return
		}
		taken++
		if !slices.Equal(handed, argv) {
			changed++
		}
		typed, behind := composeReads(argv), composeReads(handed)
		want := resolved(typed.envs, func(k string) (string, bool) { return envLookup(environ, k) })
		got := resolved(behind.envs, func(k string) (string, bool) { v, ok := values[k]; return v, ok })
		if !typed.ok || !behind.ok || !slices.Equal(got, want) || !slices.Equal(behind.args, typed.args) || behind.noTTY != typed.noTTY || behind.workdir != typed.workdir {
			t.Errorf("%q, handed to the door as %q with %q: compose reads what was typed as %+v (its variables in the caller's environment %q) and what the door runs as %+v (%q)", argv, handed, values, typed, want, behind, got)
		}
	}
	var walk func(depth int, argv []string)
	walk = func(depth int, argv []string) {
		check(argv)
		if depth > 0 && !t.Failed() {
			for _, w := range words {
				walk(depth-1, append(slices.Clip(argv), w))
			}
		}
	}
	walk(4, []string{"run"})
	walk(4, []string{"exec"})
	// The control: the door took command lines, some of them changed by the client.
	if taken == 0 || changed == 0 {
		t.Fatalf("the control: the door took %d command lines, %d of them changed by the client", taken, changed)
	}
}

// composeRead is how compose reads a run's or an exec's words: its variables as given (a name
// alone still alone), its service and command (args), and two more of its flags.
type composeRead struct {
	envs, args []string
	noTTY      bool
	workdir    string
	ok         bool
}

// composeReads is compose's reading of argv (a run or an exec, the verb first), as pflag
// parses a command's flags that are not interspersed (compose 5.5's run and exec): of its
// flags only -e, --env, -T, -w and --workdir, any other an error (ok unset). Checked against
// pflag 1.0.10 itself, on compose's own flag sets, over every command line of four of the
// words TestDoorTakesARunsWordsAsComposeReadsThem walks and a dozen more.
func composeReads(argv []string) (r composeRead) {
	for i := 1; i < len(argv); i++ {
		s := argv[i]
		switch {
		// The service: it and what follows are no flags.
		case len(s) < 2 || s[0] != '-':
			r.args, r.ok = append(r.args, argv[i:]...), true
			return r
		case s == "--":
			r.args, r.ok = append(r.args, argv[i+1:]...), true
			return r
		case s[1] == '-':
			name, value, has := strings.Cut(s[2:], "=")
			if name != "env" && name != "workdir" {
				return composeRead{}
			}
			if !has {
				if i++; i == len(argv) {
					return composeRead{}
				}
				value = argv[i]
			}
			if name == "env" {
				r.envs = append(r.envs, value)
			} else {
				r.workdir = value
			}
		default:
			// Shorthands, one after another: a flag's value is what follows an =, else for one
			// that takes a value the rest of the word, else the next word.
			for sh := s[1:]; sh != ""; {
				c, value := sh[0], ""
				switch {
				case c != 'e' && c != 'w' && c != 'T':
					return composeRead{}
				case len(sh) > 2 && sh[1] == '=':
					value, sh = sh[2:], ""
				case c == 'T':
					value, sh = "true", sh[1:]
				case len(sh) > 1:
					value, sh = sh[1:], ""
				default:
					if i++; i == len(argv) {
						return composeRead{}
					}
					value, sh = argv[i], ""
				}
				switch c {
				case 'e':
					r.envs = append(r.envs, value)
				case 'w':
					r.workdir = value
				case 'T':
					b, err := strconv.ParseBool(value)
					if err != nil {
						return composeRead{}
					}
					r.noTTY = b
				}
			}
		}
	}
	r.ok = true
	return r
}

// A project user's `docker compose --help` (or -h) before the verb is compose's own help,
// which no daemon is behind: it goes to the real docker, as a verb's own help does.
func TestDoorClientGivesComposesOwnHelp(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	dir := t.TempDir()
	bin, realBin := filepath.Join(dir, "bin"), filepath.Join(dir, "real")
	direct := filepath.Join(dir, "direct")
	write(t, filepath.Join(realBin, "docker"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+direct+"\n", 0o755)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 1\n", 0o755)
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string) {
		os.Remove(direct)
		cmd := exec.Command(filepath.Join(bin, "docker"), args...)
		cmd.Env = []string{"PATH=" + bin + ":" + realBin + ":/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir}
		cmd.Dir = dir
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(readString(direct)), string(out)
	}
	// The control: a verb's help goes to the real docker.
	if real, out := run("compose", "up", "--help"); real != "compose up --help" {
		t.Fatalf("the control: a verb's help did not go to the real docker: %q\n%s", real, out)
	}
	for _, flag := range []string{"--help", "-h"} {
		if real, out := run("compose", flag); real != "compose "+flag {
			t.Errorf("docker compose %s: the real docker was asked %q:\n%s", flag, real, out)
		}
	}
}

// The door's verbs (door.Verbs, what a project user may pass) say each flag's arity as compose's
// own table does (cli.ComposeValueFlags), which composeHelp and dryRun read: a flag one takes
// a value of and the other not would read a command's own words as compose's, or the reverse.
func TestDoorVerbsArityIsCompose(t *testing.T) {
	t.Parallel()
	for verb, flags := range door.Verbs {
		for flag, arity := range flags {
			if got := slices.Contains(cli.ComposeValueFlags[verb], flag); got != (arity == 1) {
				t.Errorf("%s %s: the door's arity %d, compose's table takes a value: %v", verb, flag, arity, got)
			}
		}
	}
}

// A project user's release shows its project id as DEVOPSY_PROJECT_ID in --env, over a value
// of its own, from the door's answer to "uids" (the id's file is the deploy user's), the one call
// a load makes, and none while the door has none for it; an answer of another form fails the
// load.
func TestProjectUsersEnvHasItsProjectID(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	root := t.TempDir()
	rel := filepath.Join(root, "shop", "prod", "releases", "1")
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", ".env"), "DEVOPSY_PROJECT_ID=0000000000000000\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	bin, asked, answer := t.TempDir(), filepath.Join(t.TempDir(), "asked"), filepath.Join(t.TempDir(), "answer")
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	// The door, behind sudo: the uids and the id as the test sets them.
	write(t, filepath.Join(bin, "sudo"), `#!/bin/sh
while [ "$1" != `+doorFlag+` ]; do shift; done
shift
echo "$*" >>`+asked+`
case $1 in
  uids) cat `+answer+` ;;
  *) exit 2 ;;
esac
`, 0o755)
	env := func() (string, int) {
		t.Helper()
		_ = os.Remove(asked)
		c := exec.Command(binary, "--env")
		c.Dir = filepath.Join(rel, remote.CodeDir)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "DEVOPSY_HOME=" + t.TempDir()}
		out, err := c.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), code
	}
	write(t, answer, "10001 10002 0123456789abcdef\n", 0o644)
	if out, code := env(); code != 0 || !strings.Contains(out, "DEVOPSY_PROJECT_ID='0123456789abcdef'\n") || !strings.HasPrefix(readString(asked), "uids ") || strings.Count(readString(asked), "\n") != 1 {
		t.Errorf("with an id (%d), the door asked %q:\n%s", code, readString(asked), out)
	}
	write(t, answer, "10001 10002\n", 0o644)
	if out, code := env(); code != 0 || strings.Contains(out, "DEVOPSY_PROJECT_ID='0123") {
		t.Errorf("with none (%d):\n%s", code, out)
	}
	write(t, answer, "10001 10002 notanid\n", 0o644)
	if out, code := env(); code == 0 || !strings.Contains(out, "no project id") {
		t.Errorf("with another answer (%d):\n%s", code, out)
	}
}

// loadRefusedBy is a release of shop/prod under a release root of its own, and the environment
// of a project user's devopsy in it whose door, behind sudo, refuses every ask with the exit in
// the file exit, saying one error line: what a load's ask for the uids meets (askDoorUIDs).
func loadRefusedBy(t *testing.T) (base, rel string, env []string, exit string) {
	t.Helper()
	root := t.TempDir()
	base = filepath.Join(root, "shop", "prod")
	rel = filepath.Join(base, "releases", "1")
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	// The images the release fetched, as its listing has them: --check-images compares them, and
	// a rollback's --images restore against releases/2's, the release it leaves.
	for _, r := range []string{rel, filepath.Join(base, "releases", "2")} {
		write(t, filepath.Join(r, images.ListFile), "busybox:1.37\tsha256:"+strings.Repeat("1", 64)+"\tweb\n", 0o644)
	}
	bin := t.TempDir()
	exit = filepath.Join(t.TempDir(), "exit")
	// docker is the door's client, and devopsy the one a listing runs (images.ListCompose).
	for _, name := range []string{"docker", "devopsy"} {
		if err := os.Symlink(binary, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	// Its words proven as a door proves them, with the token its client hands it (doorKept), so a
	// listing's devopsy's caller reads them as devopsy's (report.ProofReader).
	write(t, filepath.Join(bin, "sudo"), `#!/bin/sh
while [ "$1" != `+doorFlag+` ]; do shift; done
`+filepath.Join(bin, "devopsy")+` --say error 'the door on the uids, in its own words'
exit $(cat `+exit+`)
`, 0o755)
	// The release root is the home, as with no releases: root set, and the compose name is in
	// the environment, as a script's call of a check has it (devopsyCommand).
	return base, rel, []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1", "HOME=" + root, "COMPOSE_PROJECT_NAME=shop-prod"}, exit
}

// Every check a release's script runs loads the project first, and a project user's load asks
// the door for its uids, which answers by kind: the check exits by that kind as for its judge's
// (kindExit), a refusal remote.CheckRefusedExit, one for now remote.CheckStartAgain, a wait
// that ran out remote.LockGaveUpExit, nothing changed, and what kept the door from telling 1,
// so the script's activity tells refused, busy and failed apart. That holds for a check that
// loads in its own process, for --check-names, which leaves only compose's own failure to the
// release's up, and for one that lists the release through a devopsy of its own (--images
// check, a rollback's --images restore, --check-images: the listing's load's kind told for it,
// images.LoadKindEnv). The door
// says it, and the check only the outcome after it, as info: one refusal, one error.
func TestChecksExitByTheirLoadsKind(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	for _, check := range [][]string{
		{remote.CheckStartFlag}, {"--missing-vars"}, {"--check-mounts"}, {"--prepare-release"},
		{"--check-names", "<base>"}, {"--images", "--name", "shop-prod", "check", "<rel>"}, {cli.CheckImagesFlag},
		{"--images", "--name", "shop-prod", "restore", "<rel>", "<base>/releases/2"},
	} {
		t.Run(strings.Join(check, " "), func(t *testing.T) {
			t.Parallel()
			base, rel, env, exit := loadRefusedBy(t)
			args := strings.Fields(strings.NewReplacer("<base>", base, "<rel>", rel).Replace(strings.Join(check, " ")))
			for _, c := range []struct{ door, want int }{
				{doorAskRefused, remote.CheckRefusedExit},
				{doorForNow, remote.CheckStartAgain},
				{doorWaitRanOut, remote.LockGaveUpExit},
				{doorCouldNotTell, 1},
			} {
				write(t, exit, strconv.Itoa(c.door)+"\n", 0o644)
				out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, args...)
				if got != c.want || strings.Count(out, "devopsy: error: ") != 1 || !strings.HasPrefix(out, "devopsy: error: the door on the uids, in its own words\n") {
					t.Errorf("the door's exit %d for the load's ask: exit %d, want %d with the door's error alone as an error, said:\n%s", c.door, got, c.want, out)
				}
			}
		})
	}
}

// A command that is no check (compose's, --env, --shell) whose load the door refused says the
// door's error and its outcome after it as info, exit 1: one refusal, one error. A wait of the
// door's that ran out exits remote.LockGaveUpExit for a typed command, whose Build comes before
// anything it changes (main marks it, lockGaveUp, and the load keeps its code): run it again;
// for a hidden step that may load after a change (a sync's settle, its finish), 1; for an export
// or an import, whose load is in their check phase, a give-up too (marked at that load).
func TestLoadsDoorRefusalIsOneError(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	_, rel, env, exit := loadRefusedBy(t)
	for _, c := range []struct{ door, want int }{{doorAskRefused, 1}, {doorWaitRanOut, remote.LockGaveUpExit}} {
		write(t, exit, strconv.Itoa(c.door)+"\n", 0o644)
		for _, args := range [][]string{{"--", "ps"}, {"--env"}, {"--shell"}} {
			out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, args...)
			if got != c.want || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "devopsy: error: the door on the uids, in its own words\n") {
				t.Errorf("%s, the door's exit %d for its uids: exit %d, want %d with the door's error alone as an error, said:\n%s", strings.Join(args, " "), c.door, got, c.want, out)
			}
		}
	}
	write(t, exit, strconv.Itoa(doorWaitRanOut)+"\n", 0o644)
	if out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, cli.SyncServicesFlag, "end-import", "web"); got != 1 || !strings.Contains(out, "the door on the uids, in its own words") {
		t.Errorf("a hidden step's load whose door wait ran out: exit %d, want 1, said:\n%s", got, out)
	}
	// An export's and an import's load is in their check phase, before anything changed: a give-up.
	for _, args := range [][]string{{cli.ExportFlag, "web"}, {cli.ImportFlag, "web", "--yes"}} {
		if out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, args...); got != remote.LockGaveUpExit || !strings.Contains(out, "the door on the uids, in its own words") {
			t.Errorf("%s, its load's door wait ran out: exit %d, want %d, said:\n%s", strings.Join(args, " "), got, remote.LockGaveUpExit, out)
		}
	}
}

// --check-start renders the project's up as `devopsy -- up` would, every profile's services in
// it and the env capability's variables in its environment, and asks the door's judge on that
// file, in the project's directory, images after it when asked, passing the door's lines on: its
// exit is one to one with the door's for each kind, 0 when the judge allows, CheckStartAgain for
// a refusal of the moment, remote.CheckRefusedExit for any other refusal (both 1 on a call that
// does not ask for them), remote.LockGaveUpExit for a wait of the door's that ran out (asked or
// not: a documented code, nothing changed), 1 for what kept the door from telling, each said by
// the door alone, and 1 with one error of its own for a sudo that failed. The render is gone
// after. A user with Docker of its own, behind no door, gets 0 with nothing said and nothing
// asked.
func TestCheckStartAsksTheDoorsJudge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "capabilities", "env", "compute"), "#!/bin/sh\necho SITE_RULE=computed\n", 0o755)
	asked := filepath.Join(dir, "asked")
	if out, code := runDevopsy(t, project, nil, "--check-start", "x"); code != cli.UsageCode || !strings.Contains(out, "--check-start takes no x") {
		t.Errorf("a word it takes not (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, project, nil, "--check-start"); code != 0 || out != "" || fileExists(asked) {
		t.Errorf("a user with Docker of its own: exit %d, asked %v, said:\n%s", code, fileExists(asked), out)
	}
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	// Behind the door: its docker is devopsy, and sudo the door, which keeps what it was asked
	// and the file it was handed, and exits as told.
	bin, real := filepath.Join(dir, "bin"), filepath.Join(dir, "real")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$@\" >"+asked+"\nwhile [ \"$1\" != judge ]; do shift; done\ncp \"$3\" "+dir+"/rendered\necho 'devopsy: error: the door says no' >&2\nexit $(cat "+dir+"/exit)\n", 0o755)
	write(t, filepath.Join(real, "docker"), "#!/bin/sh\necho \"$*\" >"+dir+"/render\necho \"${SITE_RULE:-}\" >"+dir+"/site\necho \"${"+remote.CheckCodesEnv+":-}\" >"+dir+"/codes\necho '{\"name\":\"project\",\"services\":{}}'\n", 0o755)
	env := []string{"PATH=" + bin + ":" + real + ":/usr/bin:/bin"}
	// The refusals' codes only for a call that asks for them, as a script that reads them does
	// (remote.CheckCodesEnv), which nothing the check runs gets; 1 for one that does not.
	for _, c := range []struct {
		args       []string
		codes      bool
		door, code int
		said       string
	}{
		{nil, true, 0, 0, "devopsy: error: the door says no\n"},
		{[]string{"images"}, true, 0, 0, "devopsy: error: the door says no\n"},
		{nil, true, doorForNow, remote.CheckStartAgain, "devopsy: error: the door says no\n"},
		{nil, true, doorAskRefused, remote.CheckRefusedExit, "devopsy: error: the door says no\n"},
		{nil, false, doorForNow, 1, "devopsy: error: the door says no\n"},
		{nil, false, doorAskRefused, 1, "devopsy: error: the door says no\n"},
		{nil, true, doorWaitRanOut, remote.LockGaveUpExit, "devopsy: error: the door says no\n"},
		{[]string{"images"}, false, doorWaitRanOut, remote.LockGaveUpExit, "devopsy: error: the door says no\n"},
		{nil, true, doorCouldNotTell, 1, "devopsy: error: the door says no\n"},
		{nil, true, 1, 1, "devopsy: error: the door says no\ndevopsy: error: this server's check of what would start did not run: exit status 1\n"},
	} {
		write(t, filepath.Join(dir, "exit"), strconv.Itoa(c.door)+"\n", 0o644)
		env := env
		if c.codes {
			env = append(slices.Clip(env), remote.CheckCodesEnv+"=1")
		}
		out, code := runDevopsy(t, project, env, append([]string{"--check-start"}, c.args...)...)
		words := strings.Split(strings.TrimSuffix(readString(asked), "\n"), "\n")
		i := slices.Index(words, "--door")
		// --door judge <config> <file> <profiles> <dir> [images]
		if code != c.code || out != c.said || i < 0 || len(words) != i+6+len(c.args) || words[i+1] != "judge" || words[i+4] != "" ||
			!strings.HasSuffix(words[i+5], "project") || !slices.Equal(words[i+6:], c.args) {
			t.Errorf("%v (codes asked %v), the door exiting %d: exit %d, asked %q, said:\n%s", c.args, c.codes, c.door, code, readString(asked), out)
			continue
		}
		if readString(filepath.Join(dir, "rendered")) != "{\"name\":\"project\",\"services\":{}}\n" || !strings.Contains(readString(filepath.Join(dir, "render")), "--profile * config --format json") {
			t.Errorf("%v: the door was handed %q, rendered by %q", c.args, readString(filepath.Join(dir, "rendered")), readString(filepath.Join(dir, "render")))
		}
		// A start's labels come from what the env capability computes (a site's host rule).
		if got := readString(filepath.Join(dir, "site")); got != "computed\n" {
			t.Errorf("%v: rendered without the env capability's variables: %q", c.args, got)
		}
		// The ask for the codes is the check's alone: nothing it runs gets it.
		if got := readString(filepath.Join(dir, "codes")); got != "\n" {
			t.Errorf("%v: the render got %s=%q", c.args, remote.CheckCodesEnv, got)
		}
		if fileExists(words[i+3]) {
			t.Errorf("%v: the render %s stays", c.args, words[i+3])
		}
	}
}

// --check-start asks its judge with the profiles the up it judges is asked with (both through
// readComposeAsk, the judge on the plan's environment and the up on its own): the caller's
// COMPOSE_PROFILES, else the project's .env's, names trimmed and an empty one dropped.
// COMPOSE_DISABLE_ENV_FILE changes neither, set by the caller or by the project's .env, where
// the judge's plan has it and its process, which compose's library reads it from, has not:
// devopsy loads the project's .env itself. The door runs only the profiles it is handed, so a
// judge of other profiles would pass a start the door then refuses past the switch.
func TestCheckStartJudgesTheProfilesItsUpIsAskedWith(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	const dotenv = "COMPOSE_PROFILES=\" web , ,tools\"\n"
	// Behind the door: its docker is devopsy, and sudo the door, which keeps what it was asked.
	asked := filepath.Join(dir, "asked")
	bin, real := filepath.Join(dir, "bin"), filepath.Join(dir, "real")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+asked+"\n", 0o755)
	write(t, filepath.Join(real, "docker"), "#!/bin/sh\necho '{\"name\":\"project\",\"services\":{}}'\n", 0o755)
	// The profiles of the door's request (judge or compose) among what sudo was asked:
	// --door <request> <config> <file> <profiles> <directory>...
	profiles := func(request string, env []string, args ...string) string {
		os.Remove(asked)
		out, code := runDevopsy(t, project, append([]string{"PATH=" + bin + ":" + real + ":/usr/bin:/bin"}, env...), args...)
		for _, line := range strings.Split(readString(asked), "\n") {
			if _, ask, ok := strings.Cut(line, " "+doorFlag+" "+request+" "); ok {
				if words := strings.Split(ask, " "); len(words) > 2 {
					return words[2]
				}
			}
		}
		t.Fatalf("devopsy %s (%q): the door got no %s request (exit %d), asked:\n%s\nsaid:\n%s", strings.Join(args, " "), env, request, code, readString(asked), out)
		return ""
	}
	for _, c := range []struct {
		dotenv string
		env    []string
		want   string
	}{
		{dotenv, nil, "web,tools"},
		{dotenv, []string{"COMPOSE_DISABLE_ENV_FILE=1"}, "web,tools"},
		{dotenv + "COMPOSE_DISABLE_ENV_FILE=1\n", nil, "web,tools"},
		// The control: the caller's own environment wins over the project's .env, for both.
		{dotenv, []string{"COMPOSE_PROFILES=ops"}, "ops"},
	} {
		write(t, filepath.Join(project, ".devopsy", ".env"), c.dotenv, 0o644)
		judge, up := profiles("judge", c.env, "--check-start"), profiles("compose", c.env, "up", "-d")
		if judge != c.want || up != c.want {
			t.Errorf("a .env of %q under %q: the judge was asked with the profiles %q and the up with %q, want %q for both", c.dotenv, c.env, judge, up, c.want)
		}
	}
}

// A clone's directory the door refused (cloneDirReady) is that refusal, its lines as the door
// said them, never a plain directory made in its place, one it refused saying nothing too
// (doorRefusedIt), and one whose words it did not prove (doorWords: a door whose sudo rule keeps
// no token yet): one that answers nothing (no door here) still is. What a quiet ask held is
// never dropped: the door's warning beside its answer, and sudo's words where no door answers,
// pass on as they were said. An ask that goes on the plain way says the door's error line as a
// warning, only its level's tag changed (report.Logger.Settle): an error means the command
// fails, and anything that goes on is a warning.
//
// Not parallel: it sets PATH and report's default logger.
func TestCloneDirReadyPassesTheDoorsRefusalOn(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, dir := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "said"), "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+doorSays(filepath.Join(bin, "said"))+"exit 2\n", 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	into := filepath.Join(dir, "clone")
	err := cloneDirReady(into)
	if said, ok := report.SaidIn(err); !ok || !strings.HasPrefix(said.Error(), "devopsy: error: W0014: ") || fileExists(into) {
		t.Errorf("a door that refused: %v, the directory made %v", err, fileExists(into))
	}
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 2\n", 0o755)
	if err := cloneDirReady(into); !doorRefusedIt(err) || fileExists(into) {
		t.Errorf("a door that refused saying nothing: %v, the directory made %v", err, fileExists(into))
	}
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho 'devopsy: error: W0014: the settings for project users do not read' >&2\nexit 2\n", 0o755)
	var words *doorWords
	if err := cloneDirReady(into); err == nil || !errors.As(err, &words) || fileExists(into) {
		t.Errorf("a door that refused with words it did not prove: the error %v, the plain directory made %v", err, fileExists(into))
	}
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	write(t, filepath.Join(bin, "said"), "devopsy: warning: the clone's filesystem is nearly full\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho 'sudo: unable to resolve host vm1' >&2\n"+doorSays(filepath.Join(bin, "said"))+"echo "+remote.Quote(filepath.Join(dir, "door"))+"\n", 0o755)
	if err := cloneDirReady(into); err != nil || said.String() != "sudo: unable to resolve host vm1\ndevopsy: warning: the clone's filesystem is nearly full\n" {
		t.Errorf("a door's answer (%v), said:\n%s", err, said.String())
	}
	os.Remove(into)
	said.Reset()
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho 'sudo: a password is required' >&2\nexit 1\n", 0o755)
	if err := cloneDirReady(into); err != nil || !fileExists(into) || said.String() != "sudo: a password is required\n" {
		t.Errorf("no door to answer: %v, the directory made %v, said:\n%s", err, fileExists(into), said.String())
	}
	// The door, asked by a user it does not have, proves an error line and exits 1, which the
	// client takes for a server with no door: the ask goes on the plain way.
	os.Remove(into)
	said.Reset()
	write(t, filepath.Join(bin, "said"), "devopsy: error: refused: bob is not a project user here\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+doorSays(filepath.Join(bin, "said"))+"exit 1\n", 0o755)
	if err := cloneDirReady(into); err != nil || !fileExists(into) {
		t.Errorf("an ask no door refused did not go on the plain way (%v):\n%s", err, said.String())
	}
	if want := "devopsy: warning: refused: bob is not a project user here\n"; said.String() != want {
		t.Errorf("the ask went on and said:\n%s\nwant:\n%s", said.String(), want)
	}
}

// A project user's line is asked of the door on its stdin (askActivity, doorAsked), its answer
// read by exit alone: written (0), no door or no log to write it (sudo's own failure, 1, and
// the door's doorNoLog) activity.ErrNoLog, anything else the ask's error. None of the door's
// words or sudo's are said, proven or not; an ask that goes on past askQuiet is said as one wait
// for the server's activity log, and its end with its time only where the line went in: a
// stretch says its time once it went through, never on a failure.
//
// Not parallel: it sets PATH and the default logger.
func TestProjectUserAsksTheDoorForALine(t *testing.T) {
	bin := t.TempDir()
	got, exit, proved, hold := filepath.Join(bin, "got"), filepath.Join(bin, "exit"), filepath.Join(bin, "proved"), filepath.Join(bin, "hold")
	write(t, proved, "devopsy: waiting for another request's write to the server's activity log, up to 1 second\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+"cat >\""+got+"\"\necho 'sudo: said something' >&2\necho 'devopsy: error: unproven' >&2\n"+doorSays(proved)+
		"[ ! -e "+remote.Quote(hold)+" ] || waitGone "+remote.Quote(hold)+"\nexit \"$(cat \""+exit+"\")\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	said := &lockedBuffer{}
	report.SetDefault(report.New(said, false, 0))
	line := []byte(`{"kind":"switch","phase":"note","env":"shop/prod"}` + "\n")
	for _, c := range []struct {
		exit int
		want func(error) bool
	}{
		{0, func(err error) bool { return err == nil }},
		{doorNotHere, func(err error) bool { return errors.Is(err, activity.ErrNoLog) }},
		{doorNoLog, func(err error) bool { return errors.Is(err, activity.ErrNoLog) }},
		{doorAskRefused, func(err error) bool { return err != nil && !errors.Is(err, activity.ErrNoLog) }},
		{doorWaitRanOut, func(err error) bool { return err != nil && !errors.Is(err, activity.ErrNoLog) }},
	} {
		write(t, exit, strconv.Itoa(c.exit), 0o644)
		before := said.String()
		err := askActivity(line)
		if !c.want(err) || readString(got) != string(line) || said.String() != before {
			t.Errorf("the door exits %d: %v, it read %q, said:\n%s", c.exit, err, readString(got), strings.TrimPrefix(said.String(), before))
		}
	}
	// A door that answers past askQuiet: the ask's wait said, then its end with its time where
	// the line went in, and none where it failed (lost).
	const waiting, end, gaveUp = "devopsy: waiting for the server's activity log, up to ", "devopsy: done waiting for the server's activity log", "devopsy: went on without the server's activity log\n"
	for _, code := range []int{0, doorWaitRanOut} {
		write(t, exit, strconv.Itoa(code), 0o644)
		write(t, hold, "", 0o644)
		before := said.String()
		done := make(chan error, 1)
		go func() { done <- askActivity(line) }()
		for start := time.Now(); !strings.Contains(strings.TrimPrefix(said.String(), before), waiting); time.Sleep(50 * time.Millisecond) {
			if time.Since(start) > startWait {
				t.Fatalf("an ask past its quiet time said:\n%s", said.String())
			}
		}
		os.Remove(hold)
		err := <-done
		out := strings.TrimPrefix(said.String(), before)
		if (err == nil) != (code == 0) || strings.Contains(out, end) != (code == 0) || strings.HasSuffix(out, gaveUp) == (code == 0) || strings.Contains(out, "another request") || strings.Contains(out, "sudo:") || strings.Contains(out, "unproven") {
			t.Errorf("an ask past its quiet time the door exits %d: %v, said:\n%s", code, err, out)
		}
	}
}

// An ask ends within its bound (doorAskedBound) whatever the door does: one that never answers
// is ended at its own bound, and says nothing within its quiet time.
//
// Not parallel: it sets PATH and the default logger.
func TestAnAskEndsWithinItsBound(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexec sleep 60\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	said := &lockedBuffer{}
	report.SetDefault(report.New(said, false, 0))
	within := 200 * time.Millisecond
	start := time.Now()
	_, err := doorAsked(strings.NewReader(""), 64, within, "the server's activity log", doorActivityRequest)
	if took := time.Since(start); err == nil || took > doorAskedBound(within) || said.String() != "" {
		t.Errorf("a door that never answers: %v after %s, said %q", err, took, said.String())
	}
}

// A project user's read of the activity log is the door's (readOwnActivity): its answer's first
// line the project's id, the rest read as --activity reads the log; a refusal the door said is
// the read's exit, 1, nothing more said; a door its timer ended said as a read that ran out of
// time; no door to answer (sudo's own failure) said as the read's failure.
//
// Not parallel: it sets PATH and the default logger.
func TestAProjectUsersReadIsTheDoors(t *testing.T) {
	bin := t.TempDir()
	got, exit := filepath.Join(bin, "got"), filepath.Join(bin, "exit")
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s\\n' \"$@\" >\""+got+"\"\n"+
		`printf '%s\n' `+testProjectID+` '{"t":"2026-12-01T14:02:11.412Z","kind":"switch","phase":"note","env":"shop/prod","msg":"switched"}'`+"\nexit \"$(cat \""+exit+"\")\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	said := &lockedBuffer{}
	report.SetDefault(report.New(said, false, 0))
	for _, c := range []struct {
		exit, code int
		lines      int
		says       bool
	}{{0, -1, 1, false}, {doorAskRefused, 1, 0, false}, {doorWaitRanOut, 1, 0, true}, {1, 1, 0, true}} {
		write(t, exit, strconv.Itoa(c.exit), 0o644)
		before := said.String()
		id, es, code := readOwnActivity("2h")
		asked := strings.Fields(readString(got))
		if code != c.code || len(es) != c.lines || c.code < 0 && id != testProjectID || (said.String() != before) != c.says || !slices.Contains(asked, doorActivityReadRequest) || asked[len(asked)-1] != "2h" {
			t.Errorf("the door exits %d: exit %d, %d lines, asked %q, said:\n%s", c.exit, code, len(es), asked, strings.TrimPrefix(said.String(), before))
		}
	}
}
