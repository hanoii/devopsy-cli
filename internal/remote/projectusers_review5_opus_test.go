package remote

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// refusesAnotherFile is an sshd whose check refuses a file of the admin's, whatever the drop-in
// says, and whose sshd -T names its pid file once it takes its config.
const refusesAnotherFile = `echo "/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus" >&2; exit 255`

// refusesDevopsysDropIn is an sshd whose check refuses devopsy's drop-in (an option of it this
// sshd does not know), read through a link as sshd reads it.
const refusesDevopsysDropIn = `case $1 in
  -T) echo "pidfile /run/sshd.pid" ;;
  -t) if grep -q AuthorizedKeysCommandUser "$(dirname "$0")/..` + DoorSSHDropIn + `" 2>/dev/null; then
      echo "` + DoorSSHDropIn + `: line 6: Bad configuration option: DisableForwarding" >&2; exit 255
    fi ;;
esac`

// tryRun runs DoorDropInTryScript under host as the host root with bin first in PATH: what it
// said, and its exit.
func tryRun(t *testing.T, host, bin string) (string, int) {
	t.Helper()
	c := exec.Command("sh", "-c", DoorDropInTryScript("deploy"), "sh", host)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := c.CombinedOutput()
	return string(out), c.ProcessState.ExitCode()
}

// BUG (review 5): the drop-in there before is kept to put back by cp -p, which follows a link,
// so the try's put-back, and the pieces' run's after sshd refuses devopsy's drop-in, put back
// a regular file with the text of the file the link named: an admin's drop-in that is a link
// (to a file a configuration tool keeps) is a link no more, and the tool's later edits no longer
// reach sshd, though the try says devopsy changed nothing. The read takes the copy for the same
// "file" it took the link for, so nothing ever says it.
func TestDoorDropInPutBackKeepsALinkALink(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}{
		"the try, sshd refusing another file":              {refusesAnotherFile, tryRun},
		"the pieces' run, sshd refusing devopsy's drop-in": {refusesDevopsysDropIn, dropInRun},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
			t.Fatal(err)
		}
		// The admin's drop-in, a link to a file a configuration tool keeps.
		target := filepath.Join(host, "etc", "ssh", "site", "devopsy.conf")
		const admins = "# kept by the site's configuration tool\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
		write(t, target, admins)
		const link = "../site/devopsy.conf"
		drop := filepath.Join(host, DoorSSHDropIn)
		if err := os.Symlink(link, drop); err != nil {
			t.Fatal(err)
		}
		out, code := c.run(t, host, bin)
		// The control: sshd refused, and the run said so and put the drop-in back.
		if code != RootSaid || !strings.Contains(out, "sshd refuses its config") {
			t.Fatalf("%s: sshd refusing (%d):\n%s", name, code, out)
		}
		if got, err := os.Readlink(drop); err != nil || got != link {
			fi, _ := os.Lstat(drop)
			t.Errorf("%s: the admin's drop-in, a link to %s, put back as %v (readlink %q, %v):\n%s", name, link, fi.Mode(), got, err, out)
		}
		if got := readFile(target); got != admins {
			t.Errorf("%s: the file the link names changed: %q", name, got)
		}
	}
}

// BUG (review 5): the try makes sshd_config.d when the host has none (mkdir -p before anything
// is kept to put back) and leaves it when sshd refuses its config with devopsy's drop-in too,
// though it says devopsy changed nothing: a host whose sshd includes no sshd_config.d (an older
// RHEL's) gets an empty directory it never had, newer than sshd's pid file, so the read takes a
// directory devopsy made for a change of sshd's config.
func TestDoorDropInTryLeavesNoDirectoryItMade(t *testing.T) {
	t.Parallel()
	host, bin := t.TempDir(), t.TempDir()
	writeFakes(t, bin, map[string]string{"sshd": refusesAnotherFile})
	write(t, filepath.Join(host, "etc", "ssh", "sshd_config"), "PermitRootLogin prohibit-password\n")
	if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := tryRun(t, host, bin)
	// The control: sshd refused with devopsy's drop-in too, and the try said it changed nothing.
	if code != RootSaid || !strings.Contains(out, "devopsy changed nothing") {
		t.Fatalf("the try, sshd refusing another file (%d):\n%s", code, out)
	}
	if fi, err := os.Lstat(filepath.Join(host, filepath.Dir(DoorSSHDropIn))); err == nil {
		t.Errorf("the try said devopsy changed nothing, and left %s it made (%v):\n%s", filepath.Dir(DoorSSHDropIn), fi.Mode(), out)
	}
}

// BUG (review 5): a put-back that fails (its mv refused: a read-only remount, a drop-in made
// immutable meanwhile, sshd_config.d on another file system that is full) ends the run under
// set -e, and its EXIT trap then deletes the copy of the drop-in there before: the host keeps
// devopsy's drop-in, which the try promised to put back, and the admin's own drop-in is gone
// from the server. The trap removes the copy whether or not it went back.
func TestDoorDropInKeepsTheDropInBeforeWhenItsPutBackFails(t *testing.T) {
	t.Parallel()
	const admins = "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	for name, c := range map[string]struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}{
		"the try, sshd refusing another file":              {refusesAnotherFile, tryRun},
		"the pieces' run, sshd refusing devopsy's drop-in": {refusesDevopsysDropIn, dropInRun},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
			t.Fatal(err)
		}
		drop := filepath.Join(host, DoorSSHDropIn)
		write(t, drop, admins)
		// mv onto the drop-in goes the first time (put's) and fails the second (the put-back's).
		writeFakes(t, bin, map[string]string{"mv": `case $# in 3) to=$3 ;; *) to=$2 ;; esac
case $to in
  ` + Quote(drop) + `)
    n=$(cat ` + Quote(filepath.Join(host, "mvs")) + ` 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >` + Quote(filepath.Join(host, "mvs")) + `
    [ "$n" -lt 2 ] || { echo "mv: cannot move to '$to': Read-only file system" >&2; exit 1; } ;;
esac
PATH=/usr/bin:/bin exec mv "$@"`})
		out, code := c.run(t, host, bin)
		// The control: the put-back was tried, and failed.
		if n := strings.TrimSpace(readFile(filepath.Join(host, "mvs"))); n != "2" || code == 0 {
			t.Fatalf("%s: the put-back not tried, or not failed (%s moves, exit %d):\n%s", name, n, code, out)
		}
		kept := false
		_ = filepath.WalkDir(filepath.Join(host, "etc"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && readFile(p) == admins {
				kept = true
			}
			return nil
		})
		if !kept {
			t.Errorf("%s: the put-back failed, and the admin's drop-in is nowhere on the host any more, devopsy's in its place (%q):\n%s", name, readFile(drop), out)
		}
	}
}

// BUG (review 5): the pieces' run confirms a reload by sshd's pid file being newer than a mark it
// makes just before (sshdTake), and the apply's check now trusts that confirmation alone; but a
// pid file dated ahead of the clock (sshd started on a clock since stepped back, the case the
// run reloads a drop-in it wrote for) is newer than the mark before any reload, so the run says
// sshd reloaded and read the drop-in at once, though sshd never wrote its pid file again (a
// reload systemd ran that sshd did not act on), where it says it cannot tell otherwise.
func TestDoorPiecesScriptConfirmsNoReloadUnderAPidFileDatedAhead(t *testing.T) {
	t.Parallel()
	for name, ahead := range map[string]bool{"the control, a pid file an hour old": false, "a pid file an hour ahead": true} {
		at := time.Now().Add(-time.Hour)
		if ahead {
			at = time.Now().Add(time.Hour)
		}
		host, bin := sshdHost(t, `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, at)
		// systemd runs the reload, and sshd does not act on it: its pid file stays as it was.
		writeFakes(t, bin, map[string]string{"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'MainPID=4242\nId=ssh.service\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "show -p ActiveState --value ssh.service") echo active ;;
  "reload ssh.service") echo reload >>"` + host + `/reloads" ;;
esac`})
		out, code := dropInRun(t, host, bin)
		// The control: the drop-in written and sshd reloaded once.
		if !fileThere(filepath.Join(host, DoorSSHDropIn)) || hostReloads(host) != 1 {
			t.Fatalf("%s: the drop-in not written, or sshd not reloaded once (%d, %d reloads):\n%s", name, code, hostReloads(host), out)
		}
		if strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") || !strings.Contains(out, "devopsy cannot tell whether sshd read") {
			t.Errorf("%s: sshd never wrote its pid file again, and the run says its reload is confirmed (%d):\n%s", name, code, out)
		}
	}
}
