package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// syncSetup is a project with prod and its child dev on a fake server
// (this machine, root under tmp), and a run function.
type syncSetup struct {
	t                *testing.T
	root, project    string
	dot, sshLog, log string
	env              []string
	// forged is set once the test runs devopsy with remote.ProofForgedEnv, its steps printing
	// frames or announcements on purpose: its files are not swept (sweepProofs).
	forged *atomic.Bool
}

// syncBinOnce is the sync setup's fakes (ssh, docker, flock, id, mv),
// written once and hard-linked into each setup's bin: macOS checks every
// new executable on its first run, a link to one it ran is none, and
// every setup's were new. As fakeBin, read-only, so a test writing into
// one in place, which would change every setup's, fails at once.
var syncBinOnce = sync.OnceValues(func() (string, error) {
	bin, err := os.MkdirTemp(filepath.Dir(binary), "syncbin")
	if err != nil {
		return "", err
	}
	for name, script := range map[string]string{
		"fakessh": syncFakeSSH,
		"docker":  syncFakeDocker,
		// flock logs, and locks nothing unless FAKE_REAL_FLOCK names the
		// real one (Linux: a test of what a held lock shows).
		"flock": "#!/bin/sh\necho \"flock $*\" >> \"$DOCKER_LOG\"\n[ -z \"${FAKE_REAL_FLOCK:-}\" ] || exec \"$FAKE_REAL_FLOCK\" \"$@\"\nexit 0\n",
		// id says the session's user is a project user on FAKE_PROJECT_HOST
		// (one or two, from fakessh).
		"id": "#!/bin/sh\nif [ \"$*\" = -nG ] && [ -n \"${FAKE_HOST:-}\" ] && [ \"$FAKE_HOST\" = \"${FAKE_PROJECT_HOST:-}\" ]; then echo 'devopsy devopsy-projects'; exit 0; fi\nexec /usr/bin/id \"$@\"\n",
		"mv": "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n",
		// unzstd prints a snapshot's tar file plain, what the util image's zstd -dc does (the
		// test binary's unzstdHelper).
		"unzstd": "#!/bin/sh\nDEVOPSY_TEST_UNZSTD=1 exec " + remote.Quote(os.Args[0]) + " \"$1\"\n",
		// sshd runs a session's command as a server does, behind the ssh that relays it
		// (internal/testsshd); sshd mux <command> behind an ssh that is a ControlMaster's mux
		// client. The signals it came with ignored, which a shell keeps and its children
		// inherit, go with its mode: Go keeps no inherited SIGTERM's ignore. They are read
		// from its SigIgn where /proc has one (bit n-1 for signal n, its low 32 bits only, which
		// the shell's arithmetic holds), with no process per signal, else tried each in a shell.
		"sshd": "#!/bin/sh\nmode=ssh; [ \"$1\" != mux ] || { mode=mux; shift; }\nign=\n" +
			"if [ -r /proc/$$/status ]; then while read -r k v; do [ \"$k\" != SigIgn: ] || ign=${v#????????}; done </proc/$$/status; fi\n" +
			"if [ -n \"$ign\" ]; then\n" +
			"  [ $((0x$ign >> 1 & 1)) = 0 ] || mode=\"$mode INT\"\n  [ $((0x$ign >> 14 & 1)) = 0 ] || mode=\"$mode TERM\"\n  [ $((0x$ign & 1)) = 0 ] || mode=\"$mode HUP\"\n" +
			"else\n  for s in INT TERM HUP; do [ \"$({ sh -c \"kill -$s \\$\\$; echo y\"; } 2>/dev/null)\" != y ] || mode=\"$mode $s\"; done\nfi\n" +
			sshdEnv + "=$mode exec " + remote.Quote(sshdBinary) + " \"$@\"\n",
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return "", err
		}
	}
	// A root run's check in a mount namespace of its own (the door's drop-in's).
	for name, script := range testfile.MountFakes {
		if err := testfile.Write(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return "", err
		}
	}
	return bin, readOnly(bin)
})

func newSyncSetup(t *testing.T) *syncSetup {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The shared fakes, linked (syncBinOnce): a test replaces one by
	// removing its link first.
	bin := filepath.Join(tmp, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fakessh", "docker", "flock", "id", "mv", "unzstd", "sshd", "unshare", "mount"} {
		if err := os.Link(filepath.Join(shared, name), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(binary, filepath.Join(bin, "devopsy")); err != nil {
		t.Fatal(err)
	}
	// The server's sshd host keys, which a holder sends the push.
	write(t, filepath.Join(tmp, "hostkeys", "ssh_host_ed25519_key.pub"), "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g root@two\n", 0o644)
	s := &syncSetup{t: t, root: filepath.Join(tmp, "srv"), project: filepath.Join(tmp, "app"), sshLog: filepath.Join(tmp, "ssh.log"), log: filepath.Join(tmp, "docker.log"), forged: &atomic.Bool{}}
	// The sweep after the detached tars' end, and both before the directory's removal.
	t.Cleanup(func() { s.sweepProofs(tmp) })
	// Last among its cleanups but the sweep's and the directory's, so whatever a test does,
	// no detached tar writes under it as it goes.
	t.Cleanup(s.waitReleaseTars)
	home := filepath.Join(tmp, "home")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\n", 0o644)
	// The release root is there, as --server-setup leaves it: an upload refuses one missing.
	if err := os.Mkdir(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	s.dot = filepath.Join(s.project, ".devopsy")
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  solo: {}\n  nosnap: {snapshots: {manual: false}}\n  snap1: {snapshots: {manual: {keep: 1}}}\n  slow: {release: {prepare: [slow], run: deploy}}\n  bare: {parent: prod, release: {before: [local: deploy]}}\n", 0o644)
	write(t, filepath.Join(s.dot, ".env"), "DEVOPSY_SERVER=devopsy@one\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "deploy"), "#!/bin/sh\n"+proofKept+testfile.Waits+"echo \"deploy in $COMPOSE_PROJECT_NAME parent=${DEVOPSY_PARENT:-} ${DEVOPSY_PARENT_TARGET:-}\"\n"+
		// FAKE_FAIL_ONCE: the run step fails once (the file made), so a
		// FAKE_KILL_RUN beside it kills the restart that follows.
		"if [ -n \"${FAKE_FAIL_ONCE:-}\" ] && [ ! -e \"$FAKE_FAIL_ONCE\" ]; then : >\"$FAKE_FAIL_ONCE\"; exit 3; fi\n"+
		// FAKE_KILL_RUN: the activation's shell killed outright (SIGKILL,
		// the OOM killer) during its run step, once (the file made), on
		// Linux (/proc): the topmost ancestor running the script itself
		// (its first line its needs; its subshells have the same command
		// line, and above it is ssh's sh -c of it, a connection).
		"if [ -n \"${FAKE_KILL_RUN:-}\" ] && [ ! -e \"$FAKE_KILL_RUN\" ]; then : >\"$FAKE_KILL_RUN\"; p=$PPID; k=; while [ \"$p\" -gt 1 ]; do [ \"$(tr '\\0' '\\n' </proc/$p/cmdline | sed -n 3p | cut -c1-14)\" != devopsy_needs= ] || k=$p; p=$(cut -d' ' -f4 /proc/$p/stat); done; [ -z \"$k\" ] || kill -KILL $k; exit 0; fi\n"+
		// FAKE_DEPLOY_UP: the run step runs devopsy up -d, as a project's usually does.
		"[ -z \"${FAKE_DEPLOY_UP:-}\" ] || devopsy up -d\n"+
		"if [ -n \"${FAKE_SLOW_RUN:-}\" ]; then touch \"$FAKE_SLOW_RUN\"; sleep 3; echo \"deployed slowly\"; fi\n"+
		// FAKE_DEPLOY_WAIT: the run step says nothing until $FAKE_DEPLOY_WAIT.go exists, 20 s at most.
		"if [ -n \"${FAKE_DEPLOY_WAIT:-}\" ]; then : >\"$FAKE_DEPLOY_WAIT\"; waitFor \"$FAKE_DEPLOY_WAIT.go\" 20; fi\n[ -z \"${FAKE_FAIL_DEPLOY:-}\" ] || exit 3\n", 0o755)
	write(t, filepath.Join(s.dot, "commands", "slow"), "#!/bin/sh\n## Description: a slow prepare step\n"+proofKept+"if [ -n \"${FAKE_SLOW_PREPARE:-}\" ]; then touch \"$FAKE_SLOW_PREPARE\"; exec sleep 20; fi\n", 0o755)
	write(t, filepath.Join(s.dot, "commands", "show"), "#!/bin/sh\n"+proofKept+"echo \"show project=$COMPOSE_PROJECT_NAME pw=${DB_PASSWORD:-}\"\ncat\n", 0o755)
	s.env = []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":/usr/bin:/bin", "HOME=" + tmp, "DEVOPSY_HOME=" + home,
		"SSH_LOG=" + s.sshLog, "DOCKER_LOG=" + s.log, remote.HostKeysDirEnv + "=" + filepath.Join(tmp, "hostkeys"),
		// The disk the tests run on may be nearly full: --status judges
		// none, else it would exit 3 there.
		diskWarnEnv + "=off"}
	// The git a release reads, without the developer's config.
	s.env = append(s.env, testfile.GitConfigOff...)
	return s
}

// mapOf is the rsync map (uids.Map.RsyncArgs) shop's environment env takes copied data
// with on a server: its plain uids, which a test's claims give it.
func mapOf(env string) string { return strings.Join(uidsOf(env).RsyncArgs(), " ") }

// uidsOf is the uid map of shop's environment env on a server, its plain uids.
func uidsOf(env string) uids.Map {
	o, _ := uids.EnvOwner("shop", "", env)
	return uids.Map{Env: o.Plain(), Project: o.ProjectOf().Plain()}
}

// localMap is the uids an import into shop's local project maps an entry's owners to, as
// an extraction's arguments: its plain hashes, none on macOS (extractEntry).
var localMap = func() string {
	if runtime.GOOS == "darwin" {
		return "- -"
	}
	return fmt.Sprintf("%d %d", uids.HashIn(uids.EnvDomain, "env:shop"), uids.HashIn(uids.ProjectDomain, "project:shop"))
}()

// fake replaces the setup's fake name with script (replaceFake).
func (s *syncSetup) fake(name, script string) {
	s.t.Helper()
	replaceFake(s.t, filepath.Join(filepath.Dir(s.root), "bin", name), script)
}

// replaceFake writes the fake at path anew: what was there goes first, a
// sync setup's link to its shared one (syncBinOnce) included, which a
// write in place would change for every setup.
func replaceFake(t *testing.T, path, script string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	write(t, path, script, 0o755)
}

// start runs devopsy in the background with stdin, in its own session (no terminal), its
// output into the buffer it returns, which a test reads while it runs.
func (s *syncSetup) start(extra []string, stdin []byte, args ...string) (*exec.Cmd, *bytes.Buffer) {
	s.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), extra...)
	cmd.Stdin = bytes.NewReader(stdin)
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// What devopsy started may outlive it (killed, its server side goes
	// on) holding its output.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	return cmd, &errs
}

func (s *syncSetup) run(extra []string, args ...string) (string, int) {
	s.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), extra...)
	cmd.Stdin = strings.NewReader("")
	out, _ := cmd.CombinedOutput()
	s.printedNoProof(extra, out)
	return string(out), cmd.ProcessState.ExitCode()
}

// printedNoProof fails the test when what devopsy printed holds a frame's start or end or a token
// announced (remote.LeaksProof), unless extra forges them on purpose (remote.ProofForgedEnv),
// which also spares the rest of the test, and its files the sweep.
func (s *syncSetup) printedNoProof(extra []string, out []byte) {
	s.t.Helper()
	if forges(extra) {
		s.forged.Store(true)
	}
	if s.forged.Load() || frames(extra) {
		return
	}
	if remote.LeaksProof(out) {
		s.t.Errorf("devopsy printed a frame's end or a token announced:\n%q", out)
	}
}

// forges says whether env runs devopsy forging frames on purpose (remote.ProofForgedEnv).
func forges(env []string) bool {
	return slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, remote.ProofForgedEnv+"=") })
}

// frames says whether env runs devopsy as a server's in a session, with its token (report.ProofEnv,
// report.ProofFDEnv): what it prints is framed on purpose, for the test to read.
func frames(env []string) bool {
	return slices.ContainsFunc(env, func(e string) bool {
		return strings.HasPrefix(e, report.ProofEnv+"=") || strings.HasPrefix(e, report.ProofFDEnv+"=")
	})
}

// sweepProofs fails the test for each file under dir, the setup's, that holds a frame's start or
// end or a token announced (remote.LeaksProof), but a server's and a snapshot's log and their
// tokens (remote.LogFilesBut(remote.LogFile)) in a release's own directory and the shared fakes' bin, and
// for a file of tokens anywhere else (a snapshot's, an export's): a token written anywhere else
// is in a file another reader may see, a frame there one --log or a parse may take for devopsy's.
// Links are not followed. A test that forged on purpose is not swept.
func (s *syncSetup) sweepProofs(dir string) {
	if s.forged.Load() {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && path == filepath.Join(dir, "bin"):
			return filepath.SkipDir
		case !d.Type().IsRegular():
			return nil
		case slices.Contains(remote.LogFilesBut(remote.LogFile), d.Name()):
			rel := filepath.Dir(path)
			if filepath.Base(filepath.Dir(rel)) == "releases" && remote.ReleaseIDFormat.MatchString(filepath.Base(rel)) {
				return nil
			}
			if d.Name() == remote.ProofsFile {
				s.t.Errorf("%s holds a release's tokens outside its directory", path)
				return nil
			}
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		// A file of no text (a tar, a compressed snapshot, git's objects) holds any byte: only a
		// token announced counts there.
		if leak := remote.LeaksProof(b); leak && (utf8.Valid(b) && !bytes.ContainsRune(b, 0) || remote.LeaksToken(b)) {
			s.t.Errorf("%s holds a frame's start or end or a token announced:\n%q", path, b)
		}
		return nil
	})
}

// logs returns and empties the docker and ssh logs.
func (s *syncSetup) logs() (docker, ssh string) {
	d, _ := os.ReadFile(s.log)
	h, _ := os.ReadFile(s.sshLog)
	os.Remove(s.log)
	os.Remove(s.sshLog)
	return string(d), string(h)
}

// labels sets FAKE_APP and FAKE_DB (vars, lines of sh) for both sides,
// through the fake docker's files: the child's devopsy on the same server
// gets a clean environment. Empty removes them.
func (s *syncSetup) labels(vars string) {
	s.t.Helper()
	for _, p := range []string{"shop-dev", "shop-prod"} {
		if vars == "" {
			os.Remove(s.log + "." + p)
			continue
		}
		write(s.t, s.log+"."+p, vars+"\n", 0o644)
	}
}

// current is the release env's current points at: releases/<id>.
func (s *syncSetup) current(env string) string {
	l, _ := os.Readlink(filepath.Join(s.root, "shop", env, "current"))
	return strings.TrimSuffix(l, "/"+remote.CodeDir)
}

func (s *syncSetup) mnt(env string) string {
	return filepath.Join(s.root, "shop", env, "shared", "mnt")
}

func (s *syncSetup) releaseProd(extra []string, args ...string) {
	s.t.Helper()
	if out, code := s.run(extra, append([]string{"@prod", "--release"}, args...)...); code != 0 {
		s.t.Fatalf("prod release (%d):\n%s", code, out)
	}
	write(s.t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "from prod\n", 0o644)
	write(s.t, filepath.Join(s.mnt("prod"), "db", "ibdata"), "rows\n", 0o644)
	s.logs()
}

func readString(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
