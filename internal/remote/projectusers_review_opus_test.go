package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reviewFakes writes executable fakes named by their bodies into bin.
func reviewFakes(t *testing.T, bin string, fakes map[string]string) {
	t.Helper()
	for name, body := range fakes {
		write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// BUG (review round 1, Opus): sshdTake reloads sshd with no sshd -t of its own. The pieces
// run checks sshd's whole config only when it writes the drop-in (`if piece ... ; then if !
// sshd -t`), yet it reloads whenever the live sshd is behind the drop-in, a drop-in it did
// not write this time included: a setup run again after a reload it could not do or confirm
// (DoorSSHDPending), or a drop-in an older devopsy wrote that sshd never read. If
// sshd_config was broken meanwhile, a unit whose ExecReload is a bare kill -HUP (RHEL, Fedora,
// Arch) has sshd re-exec on a config it refuses and exit: no new login gets in. sshdTake's own
// comment says sshd -t is "the one check before a reload".
func TestDoorPiecesScriptChecksSSHDBeforeReloadingAnUnchangedDropIn(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	host := t.TempDir()
	bin := filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	reviewFakes(t, bin, map[string]string{
		// sshd_config broken since the drop-in was written: sshd -t refuses it.
		"sshd": `case $1 in
  -T) echo "pidfile /run/sshd.pid" ;;
  -t) echo "/etc/ssh/sshd_config line 3: Bad configuration option: Bogus" >&2; exit 255 ;;
esac`,
		"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=sshd.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value sshd.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value sshd.service") echo 4242 ;;
  "show -p ActiveState --value sshd.service") echo active ;;
  "reload sshd.service") echo reload >>"` + host + `/reloads"; touch -t 209901010000 "` + pid + `" ;;
esac`,
		"sleep": ":",
	})
	// The drop-in as this devopsy writes it, newer than what the live sshd read.
	write(t, pid, "4242\n")
	// The sshd of the pid file runs.
	if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(pid)), "proc", "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(pid, old, old); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, DoorSSHDropIn), doorDropIn("deploy"))
	cmd := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	b, _ := os.ReadFile(filepath.Join(host, "reloads"))
	if n := strings.Count(string(b), "reload"); n != 0 {
		t.Errorf("sshd reloaded %d times on a config sshd -t refuses (exit %d):\n%s", n, cmd.ProcessState.ExitCode(), out)
	}
}

// BUG (review round 1, Opus): the pieces run's groupadd failing does not stop it. Its
// `getent group "$g" >/dev/null || { groupadd --system "$g" && echo ...; }` puts groupadd
// before && inside an AND-OR list, where set -e is ignored (POSIX), so a groupadd that fails
// (a gid range spent, a locked /etc/group) goes on to write the sudo rules and sshd's drop-in
// for a group that is not there, and the run exits 0: internals/server-setup.md says it stops
// at its first failure, which it says, and applyDoorSetup counts an exit 0 as the step done.
func TestDoorPiecesScriptStopsAtAGroupNotMade(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	bin := filepath.Join(host, "bin")
	reviewFakes(t, bin, map[string]string{
		"id":       `echo users`,
		"getent":   `exit 2`,
		"groupadd": `echo "groupadd: cannot lock /etc/group; try again later." >&2; exit 10`,
		"visudo":   `:`,
		"sshd":     `:`,
	})
	cmd := exec.Command("sh", "-c", DoorPiecesScript("deploy", "/opt/bin/devopsy"), "sh", host)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	_, err := os.Stat(filepath.Join(host, DoorSudoers))
	if code := cmd.ProcessState.ExitCode(); code == 0 || err == nil {
		t.Errorf("groupadd failed, and the run went on (exit %d, sudo rules written: %v):\n%s", code, err == nil, out)
	}
}
