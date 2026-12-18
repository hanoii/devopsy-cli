package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// rebootServer is a server for --reboot: the deploy user's home (its release root) with one
// environment, shop/prod, a host root with systemd and a boot id, and a docker that answers as
// this host's, logs each call, and runs the reboot as the state files say (state/<name>):
// shutdown gives the host a new boot id and kills the act once systemd answered, as a
// shutdown does; cutrun does both before systemd answers, by a KILL; termrun TERMs the act
// before the run returns, systemd stopping; termfail TERMs it before the run fails, the system
// still running; cutearly kills the act before it
// says its boot; runfail fails the root run; blocklate fails it as logind does on a block
// inhibitor taken since the check, which it takes; rootless answers as a rootless daemon; stopping
// has systemctl say the system is stopping. Its busctl is logind's as the state files say:
// none answers without logind; block adds a block inhibitor of shutdowns to the delay one
// every list has; preparing has logind prepare the shutdown. Its ssh ends 255 on a session
// killed, as one cut by a reboot does.
type rebootServer struct {
	t                                   *testing.T
	home, host, state, log, bin, config string
	env                                 []string
}

func newRebootServer(t *testing.T) *rebootServer {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &rebootServer{t: t, home: filepath.Join(tmp, "home"), host: filepath.Join(tmp, "host"), state: filepath.Join(tmp, "state"), log: filepath.Join(tmp, "docker.log"), config: filepath.Join(tmp, "config")}
	for _, d := range []string{s.state, s.config, filepath.Join(s.host, "run", "systemd", "system"), filepath.Join(s.home, "shop", "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(s.host, "proc", "sys", "kernel", "random", "boot_id"), "boot-1\n", 0o644)
	bin := t.TempDir()
	s.bin = bin
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nsh -c \"$s\"; rc=$?\n[ $rc -gt 128 ] && exit 255\nexit $rc\n", 0o755)
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`# Each call on one line of the log, a root run's script's lines joined by spaces.
{ printf '%s' "$*" | tr '\n' ' '; echo; } >>`+s.log+`
case "$*" in
  version) ;;
  'info --format {{json .}}')
    sec='"name=seccomp,profile=builtin"'; [ -e `+s.state+`/rootless ] && sec="$sec"',"name=rootless"'
    echo '{"Name":"'"$(hostname)"'","SecurityOptions":['"$sec"']}' ;;
  'ps -q') echo c1; echo c2 ;;
  'image inspect -f {{.Id}} {{.Created}} '*)
    [ -e `+s.state+`/cutearly ] && kill -TERM $PPID
    echo "sha256:u $(date -u +%Y-%m-%dT%H:%M:%SZ)" ;;
  'run --rm --network none -i --pid host '*)
    [ -e `+s.state+`/runfail ] && { echo "Failed to reboot: Access denied" >&2; exit 1; }
    [ -e `+s.state+`/blocklate ] && { : >`+s.state+`/block; echo "Call failed: Operation denied due to active block inhibitor" >&2; exit 1; }
    # The cut ends the act before systemd's answer reaches it: this run returns only once the
    # act is gone, as a cut session's would never return to it, or the act could read its
    # success first and say the reboot was asked. The act holds a TERM off during the run, so
    # the end is the KILL a shutdown sends what outlived its TERM.
    if [ -e `+s.state+`/cutrun ]; then echo boot-2 >`+s.host+`/proc/sys/kernel/random/boot_id; p=$PPID; kill -KILL $p; waitPidGone $p; fi
    # systemd took the reboot and stops the system at once: the session's TERM comes before
    # this run returns.
    # The session ends while the run fails: the act holds the TERM off until its lines.
    [ -e `+s.state+`/termfail ] && { kill -TERM $PPID; echo "Failed to reboot: Access denied" >&2; exit 1; }
    [ -e `+s.state+`/termrun ] && { echo boot-2 >`+s.host+`/proc/sys/kernel/random/boot_id; : >`+s.state+`/stopping; kill -TERM $PPID; exit 0; }
    # systemd answers, then the shutdown comes: the act says asked and holds the locks until
    # it is killed, which waits on nothing the test does.
    if [ -e `+s.state+`/shutdown ]; then echo boot-2 >`+s.host+`/proc/sys/kernel/random/boot_id; p=$PPID; (sleep 0.2; kill -TERM $p) >/dev/null 2>&1 </dev/null & fi ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$*\" = is-system-running ] || exit 9\nif [ -e "+s.state+"/stopping ]; then echo stopping; else echo running; fi\nexit 1\n", 0o755)
	// A host's own busctl would ask the machine's logind.
	write(t, filepath.Join(bin, "busctl"), `#!/bin/sh
[ -e `+s.state+`/logind ] || { echo "Failed to connect to bus: No such file or directory" >&2; exit 1; }
delay='["shutdown","Unattended Upgrades Shutdown","Stop ongoing upgrades","delay",0,8]'
case "$*" in
  *' ListInhibitors')
    if [ -e `+s.state+`/block ]; then echo '{"type":"a(ssssuu)","data":[[["shutdown:sleep","apt","installing packages","block",0,7],'"$delay"']]}'
    else echo '{"type":"a(ssssuu)","data":[['"$delay"']]}'; fi ;;
  *' PreparingForShutdown') if [ -e `+s.state+`/preparing ]; then echo "b true"; else echo "b false"; fi ;;
  *) exit 9 ;;
esac
`, 0o755)
	s.env = []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + s.home, remote.HostRootEnv + "=" + s.host, "DEVOPSY_HOME=" + s.config}
	// Set up, its activity log in host.
	write(t, filepath.Join(s.config, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(s.host, activity.Path), "", 0o640)
	return s
}

// lines are the reboot's lines in s's activity log: its kind's and its notes'.
func (s *rebootServer) lines() []activity.Line {
	var out []activity.Line
	for _, l := range activityLines(s.t, s.host) {
		if strings.HasPrefix(l.Kind, "reboot") || l.Kind == activity.KindStillUp {
			out = append(out, l)
		}
	}
	return out
}

// bootPid is the act's stdout with its boot line's pid taken out, and that pid, 0 for none.
func bootPid(out string) (string, int) {
	m := regexp.MustCompile(`(?m)^(boot \S+ \S+) (\d+)$`).FindStringSubmatch(out)
	if m == nil {
		return out, 0
	}
	pid, _ := strconv.Atoi(m[2])
	return strings.Replace(out, m[0], m[1], 1), pid
}

// set raises the state file name.
func (s *rebootServer) set(name string) { write(s.t, filepath.Join(s.state, name), "", 0o644) }

// cmd is devopsy with args, as the server or the operator runs it.
func (s *rebootServer) cmd(args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	s.t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = s.home
	cmd.Env = s.env
	return cmd
}

// run is --reboot with args from the operator, its output and exit.
func (s *rebootServer) run(args ...string) (string, int) {
	s.t.Helper()
	out, err := s.cmd(append([]string{"@devopsy@server:", "--reboot"}, args...)...).CombinedOutput()
	return string(out), exitCode(err)
}

// step is the hidden step with args, as a session runs it: its stdout, stderr and exit.
func (s *rebootServer) step(args ...string) (string, string, int) {
	s.t.Helper()
	cmd := s.cmd(append([]string{remote.RebootStepFlag}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), exitCode(err)
}

// rebooted says whether the root run went, and with what.
func (s *rebootServer) rebooted() string {
	b, _ := os.ReadFile(s.log)
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "run ") {
			return l
		}
	}
	return ""
}

// hold takes path's lock how (syscall.LOCK_EX as a release holds its environment's), until
// the test ends.
func (s *rebootServer) hold(path string, how int) {
	s.t.Helper()
	l, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { l.Close() })
	if ok, err := tryFlock(l, how); !ok || err != nil {
		s.t.Fatal("cannot take", path, err)
	}
}

// TestRebootLook keeps the look's facts what the prompt says (the hostname, the boot id, the
// running containers, the reboot flag and its packages once each, the deploy user's projects
// and the project users', with what the reboot cuts of theirs), the look creating no lock
// file, and the prompt refused without a terminal before any act, naming --yes; a server with
// no project says so.
func TestRebootLook(t *testing.T) {
	t.Parallel()
	s := newRebootServer(t)
	write(t, filepath.Join(s.host, remote.RebootRequired), "", 0o644)
	write(t, filepath.Join(s.host, remote.RebootRequired+".pkgs"), "linux-image-amd64\ndevopsy\nlinux-image-amd64\n", 0o644)
	for _, p := range []string{"blog10", "blog9"} {
		if err := os.MkdirAll(filepath.Join(s.home, p, "prod", "releases"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(s.config, remote.ConfigFile), "door:\n  space: "+filepath.Join(s.config, "space")+"\n", 0o644)
	write(t, filepath.Join(s.config, "door", "users", "devopsy-site.yaml"), "project: site\n", 0o600)
	write(t, filepath.Join(s.config, "door", "users", "devopsy-app.yaml"), "project: app\n", 0o600)
	out, errs, code := s.step("look")
	host, _ := os.Hostname()
	if code != 0 || strings.TrimSpace(out) != `{"hostname":"`+host+`","running":2,"reboot_required":true,"packages":["linux-image-amd64","devopsy"],"projects":["blog9","blog10","shop"],"user_projects":["app","site"]}` {
		t.Fatalf("look (%d): %s%s", code, out, errs)
	}
	if fileExists(filepath.Join(s.home, "shop", "prod", ".lock")) || fileExists(setup.LockPath(setup.RecordPath(filepath.Join(s.config, remote.ConfigFile)))) {
		t.Error("the look created a lock file")
	}
	if ls := s.lines(); len(ls) != 0 {
		t.Errorf("the look wrote %+v", ls)
	}
	said, code := s.run()
	if code != 1 || !strings.Contains(said, "devopsy: error: nothing rebooted: no terminal to confirm it on\n") ||
		!strings.Contains(said, "devopsy: | this reboots "+host+" (devopsy@server): its 2 running containers stop") ||
		!strings.Contains(said, "devopsy: | its projects: blog9, blog10 and shop\n"+
			"devopsy: | project users' projects: app and site\n"+
			"devopsy: | project users' releases are not waited for: one under way is cut by the reboot\n") ||
		!strings.Contains(said, "devopsy: | add --yes:\ndevopsy: | $ devopsy ") || !strings.Contains(said, " --reboot --yes\n") || s.rebooted() != "" {
		t.Errorf("no terminal (%d):\n%s", code, said)
	}
	if err := os.RemoveAll(filepath.Join(s.config, "door")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"blog10", "blog9", "shop"} {
		if err := os.RemoveAll(filepath.Join(s.home, p)); err != nil {
			t.Fatal(err)
		}
	}
	if said, code := s.run(); code != 1 || !strings.Contains(said, "devopsy: | no project is released there\n") || strings.Contains(said, "project users") {
		t.Errorf("no project (%d):\n%s", code, said)
	}
}

// TestFewNames keeps a list in a prompt short: ten names, then how many more.
func TestFewNames(t *testing.T) {
	t.Parallel()
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	if got := fewNames(names); got != "a, b, c, d, e, f, g, h, i and j" {
		t.Errorf("ten: %q", got)
	}
	if got := fewNames(append(names, "k", "l")); got != "a, b, c, d, e, f, g, h, i, j and 2 more" {
		t.Errorf("twelve: %q", got)
	}
}

// TestRebootRefuses keeps every refusal before anything, in the look and in the act each: an
// environment's lock held (a release), the setup's lock held (an apply), a Docker that is not
// this host's, a project user; nothing rebooted, no lock left held. Each act the step ran writes
// its line, refused; the look and a project user's refused by its script write none.
func TestRebootRefuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, says string
		set        func(s *rebootServer)
		// script: refused by the session's script, before the step runs.
		script bool
	}{
		{"release", "devopsy: error: a release or another change runs in ", func(s *rebootServer) { s.hold(filepath.Join(s.home, "shop", "prod", ".lock"), syscall.LOCK_EX) }, false},
		{"setup", "devopsy: error: a setup of this server runs: nothing rebooted", func(s *rebootServer) { s.hold(filepath.Join(s.config, setup.LockFile), syscall.LOCK_EX) }, false},
		{"project user", "is a project user, and only the server's deploy user may reboot the server", func(s *rebootServer) {
			write(t, filepath.Join(s.bin, "id"), "#!/bin/sh\necho "+remote.DoorGroup+"\n", 0o755)
		}, true},
		// A sync's push or an export holds the release lock shared, with the sync lock.
		{"shared hold", "devopsy: error: a release or another change runs in ", func(s *rebootServer) {
			base := filepath.Join(s.home, "shop", "prod")
			s.hold(filepath.Join(base, ".lock"), syscall.LOCK_SH)
			s.hold(filepath.Join(base, remote.SyncLockFile), syscall.LOCK_EX)
		}, false},
		{"rootless", "devopsy: error: Docker: the Docker devopsy reaches is not this host's docker.service (rootless, or another host's: ", func(s *rebootServer) { s.set("rootless") }, false},
		// logind refuses a reboot while a block inhibitor of shutdowns holds, root's included.
		{"block inhibitor", "devopsy: error: apt holds off a shutdown (installing packages), which logind refuses while it holds: nothing rebooted\n", func(s *rebootServer) { s.set("logind"); s.set("block") }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newRebootServer(t)
			c.set(s)
			for _, step := range [][]string{{"look"}, {"act", "1"}} {
				if c.script {
					break
				}
				out, errs, code := s.step(step...)
				if code != 1 || out != "" || !strings.Contains(errs, c.says) {
					t.Errorf("%s (%d): %q\n%s", step[0], code, out, errs)
				}
			}
			if said, code := s.run(); c.script && (code != 1 || !strings.Contains(said, c.says)) {
				t.Errorf("look (%d):\n%s", code, said)
			}
			if said, code := s.run("--yes"); code != 1 || !strings.Contains(said, c.says) || s.rebooted() != "" {
				t.Errorf("--yes (%d):\n%s", code, said)
			}
			acts := 2
			if c.script {
				acts = 0
			}
			ls := s.lines()
			if len(ls) != acts || slices.ContainsFunc(ls, func(l activity.Line) bool { return l.Kind != activity.KindReboot || l.Result != activity.ResultRefused }) {
				t.Errorf("its lines %+v, want %d refused", ls, acts)
			}
		})
	}
}

// TestReboot keeps the act's order and how --reboot ends by its lines: the image readied before
// the locks, boot, the root run through systemd's chroot guard, asked, then the shutdown cutting
// the session and the wait ending on the new boot (exit 0); a root run failing says failed, its
// error, and no wait; a server that does not go down is said so once the act's bound ends.
func TestReboot(t *testing.T) {
	t.Parallel()
	host, _ := os.Hostname()
	// Asked of logind where it answers, so its inhibitors hold, without Docker's AppArmor
	// profile only where the host's AppArmor rules dbus-daemon; systemctl reboot without it.
	t.Run("back", func(t *testing.T) {
		t.Parallel()
		// Each root run's script reads its token first (remote.ProofRead).
		head := " chroot /host /bin/sh -c " + strings.ReplaceAll(remote.ProofRead(), "\n", " ")
		logind := "--pid host -v /:/host:ro --pull never " + remote.UtilImage + head + "exec busctl call " + logindManager + " Reboot b false"
		for _, c := range []struct {
			name   string
			states []string
			dbus   bool
			run    string
		}{
			{"no logind", nil, false, "--pid host -v /:/host:ro --pull never " + remote.UtilImage + head + "SYSTEMD_IGNORE_CHROOT=1 exec systemctl reboot"},
			{"logind", []string{"logind"}, false, logind},
			{"logind, AppArmor on the bus", []string{"logind"}, true, "--pid host --security-opt apparmor=unconfined -v /:/host:ro --pull never " + remote.UtilImage + head + "exec busctl call " + logindManager + " Reboot b false"},
		} {
			s := newRebootServer(t)
			for _, st := range append(c.states, "shutdown") {
				s.set(st)
			}
			if c.dbus {
				write(t, filepath.Join(s.host, "sys", "kernel", "security", "apparmor", "features", "dbus", "mask"), "acquire send receive\n", 0o644)
			}
			said, code := s.run("--yes")
			run := s.rebooted()
			if code != 0 || !strings.Contains(said, "devopsy: "+host+" reboots\n") || run != "run --rm --network none -i "+c.run {
				t.Errorf("%s (%d): %s\n%s", c.name, code, run, said)
			}
			// The act's line, ok, then the server's note once it came back, under it: its pid.
			if ls := s.lines(); len(ls) != 2 || ls[0].Kind != activity.KindReboot || ls[0].Result != activity.ResultOK ||
				ls[1].Kind != activity.KindRebooted || ls[1].Pid != ls[0].Pid || ls[1].Op != ls[0].Op {
				t.Errorf("%s: its lines %+v", c.name, ls)
			}
			b, _ := os.ReadFile(s.log)
			if calls := string(b); strings.Index(calls, "image inspect") > strings.Index(calls, "run ") {
				t.Errorf("%s: the image readied after the run:\n%s", c.name, calls)
			}
		}
	})
	// Cut before the act could say whether systemd took the reboot (its answer lost as the
	// shutdown began, or the session cut): it may reboot, and the wait tells.
	t.Run("cut at the run", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("cutrun")
		if said, code := s.run("--yes"); code != 0 || !strings.Contains(said, "devopsy: "+host+" may reboot: the session was cut before devopsy could tell whether systemd took it\n") {
			t.Errorf("(%d):\n%s", code, said)
		}
	})
	// The shutdown's TERM before the run returned: the act's line, ok, and its asked are
	// written first, and the TERM then ends the act. The operator says the server reboots.
	t.Run("TERM at the run", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("termrun")
		out, errs, code := s.step("act", "1")
		if out, _ = bootPid(out); code != 128+int(syscall.SIGTERM) || out != "boot boot-1 "+host+"\nasked\n" {
			t.Errorf("act (%d): %q\n%s", code, out, errs)
		}
		if ls := s.lines(); len(ls) != 1 || ls[0].Kind != activity.KindReboot || ls[0].Result != activity.ResultOK {
			t.Errorf("its lines %+v", ls)
		}
	})
	// A TERM at a run that failed ends the act once its failure and its failed line are
	// written: the operator ends at once, with no wait for a boot that does not come.
	t.Run("TERM at a run that fails", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("termfail")
		out, errs, code := s.step("act", "1")
		if out, _ = bootPid(out); code != 128+int(syscall.SIGTERM) || out != "boot boot-1 "+host+"\nfailed\n" ||
			!strings.Contains(errs, "devopsy: error: the reboot was not asked: Failed to reboot: Access denied\n") || strings.Contains(errs, "interrupted") {
			t.Errorf("act (%d): %q\n%s", code, out, errs)
		}
		if said, code := s.run("--yes"); code != 1 || strings.Contains(said, "reboots\n") || strings.Contains(said, "waiting for") {
			t.Errorf("--yes (%d):\n%s", code, said)
		}
	})
	// Cut before its boot was said: nothing tells whether it was asked.
	t.Run("cut early", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("cutearly")
		said, code := s.run("--yes")
		if code != 255 || !strings.Contains(said, "devopsy: error: the connection to @devopsy@server: failed or was lost, or its devopsy on the server was killed: the reboot may have been asked there\n") ||
			!strings.Contains(said, "devopsy: | $ devopsy @devopsy@server: --server-info\n") || strings.Contains(said, "waiting for") {
			t.Errorf("(%d):\n%s", code, said)
		}
	})
	t.Run("run fails", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("runfail")
		out, errs, code := s.step("act", "1")
		out, pid := bootPid(out)
		if code != 1 || out != "boot boot-1 "+host+"\nfailed\n" || !strings.Contains(errs, "devopsy: error: the reboot was not asked: Failed to reboot: Access denied\n") {
			t.Errorf("act (%d): %q\n%s", code, out, errs)
		}
		if ls := s.lines(); len(ls) != 1 || ls[0].Result != activity.ResultFailed || ls[0].Step != "ask" || ls[0].Pid != pid {
			t.Errorf("its line %+v, the act's pid %d", ls, pid)
		}
		if said, code := s.run("--yes"); code != 1 || strings.Contains(said, "reboots\n") || strings.Contains(said, "waiting for") {
			t.Errorf("--yes (%d):\n%s", code, said)
		}
	})
	// logind refusing for a block inhibitor taken since the check names its holder.
	t.Run("blocked since the check", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		s.set("logind")
		s.set("blocklate")
		out, errs, code := s.step("act", "1")
		out, _ = bootPid(out)
		if code != 1 || out != "boot boot-1 "+host+"\nfailed\n" || !strings.Contains(errs, "devopsy: error: apt holds off a shutdown (installing packages), which logind refuses while it holds: nothing rebooted\n") ||
			strings.Contains(errs, "not asked") {
			t.Errorf("act (%d): %q\n%s", code, out, errs)
		}
		if ls := s.lines(); len(ls) != 1 || ls[0].Result != activity.ResultRefused {
			t.Errorf("its line %+v", ls)
		}
	})
	t.Run("not down", func(t *testing.T) {
		t.Parallel()
		s := newRebootServer(t)
		out, errs, code := s.step("act", "1")
		out, _ = bootPid(out)
		if code != 1 || out != "boot boot-1 "+host+"\nasked\nfailed\n" || !strings.Contains(errs, "devopsy: error: the reboot was asked, and the server is still up after a second") {
			t.Errorf("act (%d): %q\n%s", code, out, errs)
		}
		// Its line went as systemd took it; the note says it stayed up.
		if ls := s.lines(); len(ls) != 2 || ls[0].Result != activity.ResultOK || ls[1].Kind != activity.KindStillUp || ls[1].Pid != ls[0].Pid {
			t.Errorf("its lines %+v", ls)
		}
	})
	// While systemd stops the system, or logind prepares the shutdown a delay inhibitor holds
	// off (the system still running), a run that failed (Docker went down under it) and a
	// shutdown longer than the bound both took the reboot, which the operator's wait follows.
	t.Run("stopping", func(t *testing.T) {
		t.Parallel()
		for _, down := range [][]string{{"stopping"}, {"logind", "preparing"}} {
			for _, state := range []string{"runfail", ""} {
				s := newRebootServer(t)
				for _, st := range down {
					s.set(st)
				}
				if state != "" {
					s.set(state)
				}
				out, errs, code := s.step("act", "1")
				if out, _ = bootPid(out); code != 0 || out != "boot boot-1 "+host+"\nasked\n" || strings.Contains(errs, "error") {
					t.Errorf("%s %s (%d): %q\n%s", down, state, code, out, errs)
				}
			}
		}
	})
}

// TestRebootActEndSaysNotAsked keeps a signal that ends the act before it told how it ended (the
// gate's close, before the root run) saying the reboot was not asked, with its failed line, once
// the gate opened: the operator, still connected, ends at once. Once told, it says nothing more.
func TestRebootActEndSaysNotAsked(t *testing.T) {
	t.Parallel()
	var out, said bytes.Buffer
	opened := false
	a := &actEnd{open: func() { opened = true }, out: &out, log: report.New(&said, false, 0)}
	if code := a.ended(syscall.SIGTERM); code != 128+int(syscall.SIGTERM) || !opened || out.String() != remote.RebootFailed+"\n" ||
		said.String() != "devopsy: error: interrupted: nothing rebooted\n" {
		t.Errorf("before it told (%d, opened %v): %q\n%s", code, opened, out.String(), said.String())
	}
	out.Reset()
	said.Reset()
	a.tell(remote.RebootAsked)
	if code := a.ended(syscall.SIGTERM); code != 128+int(syscall.SIGTERM) || out.String() != remote.RebootAsked+"\n" || said.Len() != 0 {
		t.Errorf("once told (%d): %q\n%s", code, out.String(), said.String())
	}
}

// TestReadRebootAct keeps how the act's lines read: a line the reboot cut is ignored.
func TestReadRebootAct(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		out  string
		want rebootEnd
	}{
		{"boot b1 vm1\nasked\n", rebootEnd{bootID: "b1", hostname: "vm1", asked: true}},
		{"boot b1 vm1 4242\nasked\n", rebootEnd{bootID: "b1", hostname: "vm1", pid: 4242, asked: true}},
		{"boot b1 vm1\nask", rebootEnd{bootID: "b1", hostname: "vm1"}},
		{"boot b1 vm1\nfailed\n", rebootEnd{bootID: "b1", hostname: "vm1", failed: true}},
		{"boo", rebootEnd{}},
	} {
		if got := readRebootAct([]byte(c.out)); got != c.want {
			t.Errorf("%q: %+v", c.out, got)
		}
	}
}

// TestAwaitBoot keeps the wait's end: a new boot ends it, a try with no answer never does,
// and at the bound the last try decides the words, the old boot once then silence being a
// server that went down and did not come back.
func TestAwaitBoot(t *testing.T) {
	t.Parallel()
	end := rebootEnd{bootID: "b1", hostname: "vm1"}
	tries := func(answers ...string) func(context.Context) (string, bool) {
		i := 0
		return func(context.Context) (string, bool) {
			a := answers[min(i, len(answers)-1)]
			i++
			return a, a != ""
		}
	}
	for _, c := range []struct {
		name    string
		answers []string
		want    string
	}{
		{"back", []string{"b1", "", "", "b2"}, ""},
		{"same boot", []string{"b1"}, "vm1 still runs since the same boot after a second: it did not reboot"},
		{"no answer", []string{"b1", ""}, "vm1 did not answer in a second since its reboot"},
	} {
		var buf bytes.Buffer
		err := awaitBoot(context.Background(), report.New(&buf, false, 0), end, time.Second, time.Millisecond, tries(c.answers...))
		if got := ""; err != nil {
			got = err.Error()
			if got != c.want {
				t.Errorf("%s: %q", c.name, got)
			}
		} else if c.want != "" || !strings.Contains(buf.String(), "devopsy: done waiting for vm1 to come back") {
			t.Errorf("%s: no error\n%s", c.name, buf.String())
		}
	}
}

// TestRebootActHoldsTheSetup keeps the act holding the setup's lock once the reboot is asked, so
// an apply started then waits on it rather than running into the shutdown: on a server whose
// record's home is not there yet, which it makes as an apply does, and on one with the gate's
// directory, where the act closes the gate, though the stop waits only for the environments'
// locks.
func TestRebootActHoldsTheSetup(t *testing.T) {
	t.Parallel()
	for name, server := range map[string]func(*testing.T) *rebootServer{
		"no record's home": func(t *testing.T) *rebootServer {
			s := newRebootServer(t)
			if err := os.RemoveAll(s.config); err != nil {
				t.Fatal(err)
			}
			return s
		},
		"the gate's directory": func(t *testing.T) *rebootServer {
			s, _ := rebootWithGate(t, true)
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := server(t)
			cmd := s.cmd(remote.RebootStepFlag, "act", "3")
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Wait()
			sc := bufio.NewScanner(out)
			for sc.Scan() && sc.Text() != remote.RebootAsked {
			}
			// What applyLock does, as an apply started now would.
			record := setup.RecordPath(filepath.Join(s.config, remote.ConfigFile))
			if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
				t.Fatal(err)
			}
			l, err := os.OpenFile(setup.LockPath(record), os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if ok, _ := tryFlock(l, syscall.LOCK_EX); ok {
				t.Error("a setup took its lock while the reboot's act held the server")
			}
			_, _ = io.Copy(io.Discard, out)
		})
	}
}

// rebootWithGate is a server for --reboot whose ordered shutdown made its gate's directory, and,
// with boot, enabled its boot unit.
func rebootWithGate(t *testing.T, boot bool) (*rebootServer, string) {
	t.Helper()
	s := newRebootServer(t)
	if err := os.MkdirAll(filepath.Join(s.host, setup.ShutdownGateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if boot {
		write(t, filepath.Join(s.host, setup.BootUnitLink), "", 0o644)
	}
	return s, filepath.Join(s.host, setup.ShutdownGate)
}

// TestRebootClosesNoGateWithoutABootUnit keeps --reboot from closing the gate where the boot unit
// is not enabled: the stop refuses there, and nothing would open the gate after the boot.
func TestRebootClosesNoGateWithoutABootUnit(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, false)
	s.set("shutdown")
	s.step("act", "3")
	if gateClosed(gate) {
		t.Errorf("the reboot closed the shutdown's gate on a server whose boot unit is not enabled: nothing opens it after the boot")
	}
}

// TestRebootNotDownOpensTheGate keeps a reboot asked that does not come (the server still up past
// the act's bound) failing, saying so, and opening the gate it closed: no shutdown, and so no
// start, follows.
func TestRebootNotDownOpensTheGate(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	out, errs, code := s.step("act", "1")
	if code != 1 || !strings.HasSuffix(out, remote.RebootAsked+"\n"+remote.RebootFailed+"\n") {
		t.Fatalf("act (%d): %q\n%s", code, out, errs)
	}
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot that did not come:\n%s", errs)
	}
}

// TestRebootAskedAndCutOpensTheGateOnAServerStillUp keeps the act opening the gate it closed when
// its session ends (the watcher's signal) once the reboot was asked, the server still up: a
// shutdown that follows closes the gate again itself.
func TestRebootAskedAndCutOpensTheGateOnAServerStillUp(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	cmd := s.cmd(remote.RebootStepFlag, "act", "5")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	asked := false
	for sc := bufio.NewScanner(out); sc.Scan(); {
		if sc.Text() == remote.RebootAsked {
			asked = true
			break
		}
	}
	if !asked || !gateClosed(gate) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the act: asked %v, the gate closed %v: want the reboot asked under a closed gate", asked, gateClosed(gate))
	}
	// The session ends: the watcher's signal.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, out)
	_ = cmd.Wait()
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot asked that did not come, its act ended by a signal on a server still up")
	}
}

// TestRebootNotAskedKeepsAGateItFoundClosed keeps a reboot not asked (the root run failing) from
// opening a gate it found closed: a start still under way after a boot keeps it closed.
func TestRebootNotAskedKeepsAGateItFoundClosed(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	write(t, gate, "", 0o644)
	s.set("runfail")
	if out, errs, code := s.step("act", "1"); code != 1 || !strings.HasSuffix(out, remote.RebootFailed+"\n") {
		t.Fatalf("act (%d): %q\n%s", code, out, errs)
	}
	if !gateClosed(gate) {
		t.Errorf("a reboot not asked opened the shutdown's gate it found closed, the start after a shutdown still under way")
	}
}

// TestRebootNotAskedOpensTheGateWithItsSessionGone keeps a reboot not asked (the root run failing)
// opening the gate the act closed though its session is gone: its write of the failure to a pipe
// nothing reads never ends it with the gate closed.
func TestRebootNotAskedOpensTheGateWithItsSessionGone(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	s.set("runfail")
	cmd := s.cmd(remote.RebootStepFlag, "act", "1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The session's stderr gone: nothing reads what the act says.
	w.Close()
	r.Close()
	_ = cmd.Wait()
	if s.rebooted() == "" || !strings.HasPrefix(stdout.String(), remote.RebootBoot+" ") {
		t.Fatalf("the act ended before it asked the reboot: %q, the root run %q", stdout.String(), s.rebooted())
	}
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot not asked, the act ended by its write to a session gone: %q", stdout.String())
	}
}
