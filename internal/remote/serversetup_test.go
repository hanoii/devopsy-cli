package remote

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// setupHostRoot is a host root for SetupRootScript: the live kernel settings low, fakes of dockerd
// (FAKE_DOCKERD_REFUSES), sysctl and systemctl (FAKE_SYSTEMCTL_FAILS) logging to calls.
func setupHostRoot(t *testing.T) (host, bin string) {
	t.Helper()
	dir := t.TempDir()
	host, bin = filepath.Join(dir, "host"), filepath.Join(dir, "bin")
	for _, d := range []string{"run", "etc"} {
		if err := os.MkdirAll(filepath.Join(host, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The kernel's defaults, each below devopsy's.
	for _, c := range setup.Sysctls {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(host, setup.SysctlPath(c.Key))), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(host, setup.SysctlPath(c.Key)), []byte(kernelDefault(c)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"dockerd":   "#!/bin/sh\necho \"dockerd $*\" >>\"$CALLS\"\n[ -z \"${FAKE_DOCKERD_REFUSES:-}\" ] || { echo 'unknown key' >&2; exit 1; }\necho 'configuration OK'\n",
		"sysctl":    "#!/bin/sh\necho \"sysctl $*\" >>\"$CALLS\"\nk=${2%%=*}\necho \"${2#*=}\" >\"$HOST/proc/sys/$(echo \"$k\" | tr . /)\"\n",
		"systemctl": "#!/bin/sh\necho \"$SYSTEMD_IGNORE_CHROOT systemctl $*\" >>\"$CALLS\"\n[ -z \"${FAKE_SYSTEMCTL_FAILS:-}\" ] || exit 1\n",
	}
	for name, text := range fakes {
		if err := testfile.Write(filepath.Join(bin, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return host, bin
}

// The root script puts only what differs, each file after its check, daemon.json's by dockerd
// itself, and a failed check leaves the file as it was; the live kernel settings rise only when lower;
// the release root is made; a drop-in put is reloaded; the restart marker and the system's flag rise only when
// daemon.json changed and Docker is not restarted now, and a restart is queued, daemon-reload
// first, or marked when systemctl refuses.
func TestSetupRootScript(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("sh", "-n", "-c", SetupRootScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	host, bin := setupHostRoot(t)
	calls := filepath.Join(host, "calls")
	root := filepath.Join(filepath.Dir(host), "srv", "releases")
	dropin, err := setup.MountsDropInText(root)
	if err != nil {
		t.Fatal(err)
	}
	run := func(env []string, args ...string) (string, int) {
		t.Helper()
		os.Remove(calls)
		c := exec.Command("sh", append([]string{"-c", SetupRootScript, "sh"}, args...)...)
		c.Env = append(append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOST="+host, "CALLS="+calls), env...)
		out, _ := c.CombinedOutput()
		return string(out), c.ProcessState.ExitCode()
	}
	read := func(p string) string {
		data, _ := os.ReadFile(filepath.Join(host, p))
		return string(data)
	}
	owner := "0:0" // never used: nothing here is root's
	daemon := "{\n  \"live-restore\": true\n}\n"
	// The server's devopsy finds nothing against the deploy user's record (DeployUserOtherFlag).
	nothing := filepath.Join(t.TempDir(), "devopsy")
	if err := testfile.Write(nothing, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	all := []string{host, owner, "1", root, daemon, setup.SysctlText(), dropin, "1", "", "inv-1", "", "", setup.DeployUserText("deploy"), nothing}
	out, code := run(nil, all...)
	for _, want := range []string{"put " + setup.DeployUserFile + "\n", "made " + root + "\n", "put " + setup.DaemonFile + "\n", "put " + setup.SysctlFile + "\n", "raised net.core.rmem_max to 7500000\n", "raised net.core.wmem_max to 7500000\n", "raised net.ipv4.ip_nonlocal_bind to 1\n", "put " + setup.MountsDropIn + "\n", "marked\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("first run: no %q (%d):\n%s", want, code, out)
		}
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Errorf("the root not made: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(host, setup.DaemonFile)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("a daemon.json made: %v, %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Join(host, setup.DeployUserFile)); err != nil || fi.Mode().Perm() != 0o644 || read(setup.DeployUserFile) != setup.DeployUserText("deploy") {
		t.Errorf("the deploy user's record: %v, %q", err, read(setup.DeployUserFile))
	}
	if read(setup.DaemonFile) != daemon || read(setup.SysctlFile) != setup.SysctlText() || read(setup.MountsDropIn) != dropin {
		t.Errorf("the files:\n%s\n%s\n%s", read(setup.DaemonFile), read(setup.SysctlFile), read(setup.MountsDropIn))
	}
	if read(setup.RestartMarker) != "inv-1\n" || read(RebootRequired+".pkgs") != "devopsy\n" {
		t.Errorf("the marker %q, the flag's packages %q", read(setup.RestartMarker), read(RebootRequired+".pkgs"))
	}
	if c := read("calls"); !strings.Contains(c, "dockerd --validate --config-file ") || !strings.Contains(c, "sysctl -qw net.core.rmem_max=7500000") || !strings.Contains(c, "1 systemctl daemon-reload\n") || strings.Index(c, "daemon-reload") > strings.Index(c, "dockerd --validate") || strings.Contains(c, "restart") {
		t.Errorf("calls:\n%s", c)
	}

	// Again: nothing differs, so nothing is said, marked or raised.
	if err := os.Remove(filepath.Join(host, setup.RestartMarker)); err != nil {
		t.Fatal(err)
	}
	if out, code := run(nil, all...); code != 0 || out != "" || read(setup.RestartMarker) != "" || strings.Contains(read("calls"), "sysctl") {
		t.Errorf("a second run (%d):\n%s\ncalls:\n%s", code, out, read("calls"))
	}

	// A daemon.json dockerd refuses: left as it was, nothing marked.
	refused := []string{host, owner, "", root, "{\"bad\": 1}\n", "", "", "", "", "inv-1"}
	if out, code := run([]string{"FAKE_DOCKERD_REFUSES=1"}, refused...); code != RootPutRefused || !strings.Contains(out, "did not pass its check") || read(setup.DaemonFile) != daemon || read(setup.RestartMarker) != "" {
		t.Errorf("a refused daemon.json (%d):\n%s\nthe file: %s", code, out, read(setup.DaemonFile))
	}
	// Beside the other puts: daemon.json last, its refusal ends the run with the others put.
	if err := os.Remove(filepath.Join(host, setup.SysctlFile)); err != nil {
		t.Fatal(err)
	}
	beside := []string{host, owner, "", root, "{\"bad\": 1}\n", setup.SysctlText(), "", "", "", "inv-1"}
	if out, code := run([]string{"FAKE_DOCKERD_REFUSES=1"}, beside...); code != RootPutRefused || !strings.Contains(out, "put "+setup.SysctlFile+"\n") || read(setup.SysctlFile) != setup.SysctlText() || read(setup.DaemonFile) != daemon {
		t.Errorf("a refused daemon.json beside the sysctl file (%d):\n%s", code, out)
	}

	// A restart: the marker written first with the id read before it, the unit's start
	// counter cleared (a restart asked is no crash loop), daemon-reload, the restart queued.
	write := func(p, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(host, p), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(setup.RestartMarker, "inv-0\n")
	changed := []string{host, owner, "", root, "{\"live-restore\": false}\n", "", "", "", "restart", "inv-1"}
	out, code = run(nil, changed...)
	c := read("calls")
	if code != 0 || !strings.HasSuffix(out, "asked\nqueued\n") || read(setup.RestartMarker) != "inv-1\n" ||
		!strings.HasPrefix(c, "dockerd --validate --config-file ") || !strings.HasSuffix(c, "1 systemctl reset-failed docker.service\n1 systemctl daemon-reload\n1 systemctl restart --no-block docker.service\n") {
		t.Errorf("a restart (%d):\n%s\ncalls:\n%s", code, out, read("calls"))
	}

	// A daemon.json dockerd refuses, whoever wrote it: never restarted on, which would keep
	// Docker down.
	if out, code := run([]string{"FAKE_DOCKERD_REFUSES=1"}, host, owner, "", root, "", "", "", "", "restart", "inv-2"); code != RootPutRefused || !strings.Contains(out, "so Docker would not start again: not restarted") || strings.Contains(read("calls"), "systemctl") {
		t.Errorf("a restart on a file dockerd refuses (%d):\n%s", code, out)
	}

	// systemctl refused from the chroot: said, and marked for the next restart.
	out, code = run([]string{"FAKE_SYSTEMCTL_FAILS=1"}, host, owner, "", root, "", "", "", "", "restart", "inv-2")
	if code != 0 || !strings.Contains(out, "systemctl could not restart Docker") || !strings.Contains(out, "nosystemctl\nmarked\n") || read(setup.RestartMarker) != "inv-2\n" {
		t.Errorf("systemctl refused (%d):\n%s", code, out)
	}
}

// The merge keeps daemon.json as its admin has it but for devopsy's parts, its mode and owner
// included: a file closed to others (a proxy's credentials in its proxies) stays closed, and
// only a file devopsy makes gets 644, root's.
func TestSetupRootScriptKeepsTheDaemonFilesMode(t *testing.T) {
	t.Parallel()
	host, bin := setupHostRoot(t)
	file := filepath.Join(host, setup.DaemonFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"proxies": {"http-proxy": "http://user:secret@proxy.example.com:3128"}}`), 0o640); err != nil {
		t.Fatal(err)
	}
	merged := "{\n  \"live-restore\": true,\n  \"proxies\": {\n    \"http-proxy\": \"http://user:secret@proxy.example.com:3128\"\n  }\n}\n"
	c := exec.Command("sh", "-c", SetupRootScript, "sh", host, "0:0", "", filepath.Join(host, "srv"), merged, "", "", "", "", "inv-1")
	c.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOST="+host, "CALLS="+filepath.Join(host, "calls"))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o640 {
		t.Errorf("daemon.json was 640 and is %o after the merge", got)
	}
}

// A daemon.json that is a link (to a file a config tool or an admin keeps elsewhere) stays a
// link at the merge, the file it names written, so what Docker reads is the merge.
func TestSetupRootScriptKeepsADaemonFileBehindALink(t *testing.T) {
	t.Parallel()
	host, bin := setupHostRoot(t)
	file := filepath.Join(host, setup.DaemonFile)
	kept := filepath.Join(host, "srv", "config", "daemon.json")
	for _, d := range []string{filepath.Dir(file), filepath.Dir(kept)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(kept, []byte(`{"debug": true}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kept, file); err != nil {
		t.Fatal(err)
	}
	merged := "{\n  \"debug\": true,\n  \"live-restore\": true\n}\n"
	c := exec.Command("sh", "-c", SetupRootScript, "sh", host, "0:0", "", filepath.Join(host, "srv"), merged, "", "", "", "", "inv-1")
	c.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOST="+host, "CALLS="+filepath.Join(host, "calls"))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if fi, err := os.Lstat(file); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("daemon.json was a link and is %v after the merge (%v)", fi.Mode(), err)
	}
	if data, _ := os.ReadFile(kept); string(data) != merged {
		t.Errorf("the file the link names holds %q, not the merge", data)
	}
}

// The root run puts the deploy user's record only where the server's devopsy, asked as root
// under the run's host root (DeployUserOtherFlag) before it makes the record and again after,
// says nothing against it; whatever it says (another deploy user, a record naming another or
// one it cannot read) is printed on its own line and ends the run with 4 before anything else,
// a record there left as it is, and a devopsy that fails to answer reads as one it cannot read.
func TestSetupRootScriptAsksTheServersDevopsy(t *testing.T) {
	t.Parallel()
	host, bin := setupHostRoot(t)
	calls := filepath.Join(t.TempDir(), "du-calls")
	fake := filepath.Join(t.TempDir(), "devopsy")
	if err := testfile.Write(fake, []byte("#!/bin/sh\necho \"$DEVOPSY_INTERNAL_HOST_ROOT $*\" >>"+calls+"\n[ -z \"${FAKE_DU_EXIT:-}\" ] || exit \"$FAKE_DU_EXIT\"\nprintf '%s' \"${FAKE_DU_SAID:-}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(host, "srv")
	record := filepath.Join(host, setup.DeployUserFile)
	run := func(env ...string) (string, int) {
		t.Helper()
		os.Remove(calls)
		c := exec.Command("sh", "-c", SetupRootScript, "sh", host, "1000:1000", "", root, "", "", "", "", "", "inv-1", "", "", setup.DeployUserText("admin"), fake)
		c.Env = append(append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOST="+host, "CALLS="+filepath.Join(host, "calls")), env...)
		out, _ := c.CombinedOutput()
		return string(out), c.ProcessState.ExitCode()
	}
	other := SetupOther + "\tops\tits setup record /home/ops/.config/devopsy/server.yaml"
	if out, code := run("FAKE_DU_SAID=" + other); code != RootPutRefused || !strings.Contains(out, other+"\n") || readFile(record) != "" || strings.Contains(out, SetupPut) {
		t.Errorf("another deploy user (%d), the record %q:\n%s", code, readFile(record), out)
	}
	if out, code := run("FAKE_DU_EXIT=1"); code != RootPutRefused || !strings.Contains(out, SetupUnread+"\t") || readFile(record) != "" {
		t.Errorf("a devopsy that does not answer (%d):\n%s", code, out)
	}
	if out, code := run(); code != 0 || !strings.Contains(out, SetupPut+" "+setup.DeployUserFile+"\n") || readFile(record) != setup.DeployUserText("admin") ||
		readFile(calls) != strings.Repeat(host+" "+DeployUserOtherFlag+" admin 1000 "+root+"\n", 2) {
		t.Errorf("nothing against it (%d), asked %q:\n%s", code, readFile(calls), out)
	}
	// A record there naming another user, which the server's devopsy says: left as it is.
	write(t, record, setup.DeployUserText("deploy"))
	said := SetupOther + "\tdeploy\tthe record " + setup.DeployUserFile + " names it"
	if out, code := run("FAKE_DU_SAID=" + said); code != RootPutRefused || readFile(record) != setup.DeployUserText("deploy") || strings.Contains(out, SetupPut+" "+setup.DeployUserFile) {
		t.Errorf("the root run replaced a record naming another user (%d): %q\n%s", code, readFile(record), out)
	}
}

// A root run the server's devopsy refuses the deploy user's record to leaves nothing beside
// where the record goes: no file of its own making stays in /etc/devopsy.

func TestSetupRootScriptRefusedLeavesNoFile(t *testing.T) {
	t.Parallel()
	host, bin := setupHostRoot(t)
	fake := filepath.Join(t.TempDir(), "devopsy")
	said := SetupOther + "\tops\tits setup record /home/ops/.config/devopsy/server.yaml"
	if err := testfile.Write(fake, []byte("#!/bin/sh\nprintf '%s' \""+said+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", SetupRootScript, "sh", host, "1000:1000", "", filepath.Join(host, "srv"), "", "", "", "", "", "inv-1", "", "", setup.DeployUserText("admin"), fake)
	c.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOST="+host, "CALLS="+filepath.Join(host, "calls"))
	out, _ := c.CombinedOutput()
	if code := c.ProcessState.ExitCode(); code != RootPutRefused {
		t.Fatalf("the run was not refused (%d):\n%s", code, out)
	}
	left, _ := filepath.Glob(filepath.Join(host, filepath.Dir(setup.DeployUserFile), "*"))
	if len(left) != 0 {
		t.Errorf("a refused run left %v", left)
	}
}

// The activity log's root run parses as sh; what it does runs through the setup's tests
// (cmd/devopsy), against their fakes of chattr, lsattr, usermod and logrotate.
func TestActivityRootScriptParses(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("sh", "-n", "-c", ActivityRootScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

// The activity log's root run judges the path again before it acts, what the facts judged
// changed since: a directory above the log others may write since makes it touch nothing,
// say why, and exit RootSaid.
func TestActivityRootScriptJudgesThePathAgain(t *testing.T) {
	t.Parallel()
	// The path as it is, no link in it (macOS's /var), so only the directory others may write
	// refuses it.
	host, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(host, "var", "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lib, 0o777); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	c := exec.Command("sh", "-c", ActivityRootScript, "sh", host, owner, "deploy", "", "", "dir log")
	out, err := c.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != RootSaid || !strings.Contains(string(out), "error: ") {
		t.Errorf("exit %v:\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(host, activity.Dir)); err == nil {
		t.Error("the log's directory was made under a directory others may write")
	}
}

// The run takes no log directory others may write, root's as it may be: they could have put
// names there, and swap the log for a link while the run acts on it (here the fake chmod does,
// as the run would close the directory). It refuses before touching anything.
func TestActivityRootScriptRefusesADirectoryOthersWrite(t *testing.T) {
	t.Parallel()
	// The path as it is, no link in it (macOS's /var), so safe_path takes it.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host, bin := filepath.Join(tmp, "host"), filepath.Join(tmp, "bin")
	dir, log, victim := filepath.Join(host, activity.Dir), filepath.Join(host, activity.Path), filepath.Join(tmp, "victim")
	for _, d := range []string{dir, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The log's directory root's (the test's user, under a host root) and others' to write.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	for f, mode := range map[string]os.FileMode{log: 0o644, victim: 0o600} {
		if err := os.WriteFile(f, []byte("x\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod, err := exec.LookPath("chmod")
	if err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(bin, "chmod"), []byte(`#!/bin/sh
for last; do :; done
if [ "$last" = "`+dir+`" ]; then rm -f "`+log+`" && ln -s "`+victim+`" "`+log+`"; fi
exec "`+chmod+`" "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	c := exec.Command("sh", "-c", ActivityRootScript, "sh", host, owner, "deploy", "", "", "dir log")
	// chown is in /usr/sbin on macOS.
	c.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")+":/usr/sbin:/sbin")
	out, err := c.CombinedOutput()
	fi, serr := os.Stat(victim)
	if serr != nil {
		t.Fatal(serr)
	}
	var ee *exec.ExitError
	if got := fi.Mode().Perm(); got != 0o600 || !errors.As(err, &ee) || ee.ExitCode() != RootSaid {
		t.Errorf("the file a name swapped in leads to went from 0600 to %04o (%v):\n%s", got, err, out)
	}
}

// The projects' files' directory is made the deploy user's alone (0700), given back where it is
// there with another mode, and refused, said, where its name is a link.
func TestActivityRootScriptMakesTheProjectsDirectory(t *testing.T) {
	t.Parallel()
	// The path as it is, no link in it (macOS's /var), so safe_path takes it.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host := filepath.Join(tmp, "host")
	if err := os.MkdirAll(filepath.Join(host, "var", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(host, activity.ProjectsDir)
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	run := func() (string, error) {
		c := exec.Command("sh", "-c", ActivityRootScript, "sh", host, owner, "deploy", "", "", "dir log projects")
		// chown is in /usr/sbin on macOS.
		c.Env = append(os.Environ(), "PATH="+os.Getenv("PATH")+":/usr/sbin:/sbin")
		out, err := c.Output()
		return string(out), err
	}
	mode := func() os.FileMode {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode()
	}
	if out, err := run(); err != nil || !slices.Contains(strings.Split(out, "\n"), ActivityMadeProjects) || mode() != os.ModeDir|setup.ProjectsDirMode {
		t.Errorf("made (%v, %v):\n%s", err, mode(), out)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err != nil || !slices.Contains(strings.Split(out, "\n"), ActivityOwnedProjects) || mode() != os.ModeDir|setup.ProjectsDirMode {
		t.Errorf("given back (%v, %v):\n%s", err, mode(), out)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmp, p); err != nil {
		t.Fatal(err)
	}
	out, err := run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != RootSaid || !slices.Contains(strings.Split(out, "\n"), ActivityLogFailed) || mode()&os.ModeSymlink == 0 {
		t.Errorf("a link refused (%v):\n%s", err, out)
	}
}

// A failure inside the log's step (here its directory not made, /var/lib taking no new name)
// leaves the rest of that step, said, and the rotation, a step of its own, is still put; the
// run exits RootSaid.
func TestActivityRootScriptPutsTheRotationAfterTheLogFailed(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root makes a directory whatever its parent's mode")
	}
	// The path as it is, no link in it (macOS's /var), so safe_path takes it.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host, bin := filepath.Join(tmp, "host"), filepath.Join(tmp, "bin")
	lib := filepath.Join(host, "var", "lib")
	for _, d := range []string{lib, filepath.Join(host, "etc"), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// /var/lib takes no new name (a read-only filesystem, a full disk): the log's directory is
	// not made.
	if err := os.Chmod(lib, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lib, 0o755) })
	if err := testfile.Write(filepath.Join(bin, "logrotate"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	rotate := setup.LogrotateText("deploy", "adm", 10<<20, 366)
	c := exec.Command("sh", "-c", ActivityRootScript, "sh", host, owner, "deploy", "", rotate, "dir log")
	c.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")+":/usr/sbin:/sbin")
	out, err := c.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != RootSaid || !slices.Contains(strings.Split(string(out), "\n"), ActivityLogFailed) {
		t.Fatalf("the log's step did not fail as the test means it to (%v):\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(host, activity.Dir)); err == nil {
		t.Fatal("the log's directory was made")
	}
	if !slices.Contains(strings.Split(string(out), "\n"), ActivityPutRotate) {
		t.Errorf("the rotation, an independent step, was not put after the log's step failed:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(host, setup.LogrotateFile)); err != nil || string(b) != rotate {
		t.Errorf("%s: %v", setup.LogrotateFile, err)
	}
}

// The restart flag marks what waits for a restart, holding what it is given, and
// raises the system's flag with devopsy in its .pkgs once, keeping the packages there.
func TestHostRestartFlag(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("sh", "-n", "-c", hostRestartFlag).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	host := t.TempDir()
	if err := os.Mkdir(filepath.Join(host, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	pkgs := filepath.Join(host, RebootRequired+".pkgs")
	if err := os.WriteFile(pkgs, []byte("linux-image-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "set -eu\n"+hostRestartFlag+`restart_flag /run/docker-mark "$1"
restart_flag /run/docker-mark "$1"`, "sh", "id-1")
	c.Env = append(os.Environ(), "host_root="+host)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for file, want := range map[string]string{
		"/run/docker-mark": "id-1\n", RebootRequired: "", RebootRequired + ".pkgs": "linux-image-amd64\ndevopsy\n",
	} {
		if data, err := os.ReadFile(filepath.Join(host, file)); err != nil || string(data) != want {
			t.Errorf("%s holds %q (%v), want %q", file, data, err, want)
		}
	}
}

// kernelDefault is a fresh kernel's value of c, below devopsy's: the socket buffers'
// 212992, ip_nonlocal_bind's 0.
func kernelDefault(c setup.Sysctl) string {
	if c.Min == 1 {
		return "0\n"
	}
	return "212992\n"
}
