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

// BUG (review 6): the drop-in's EXIT trap (doorDropInSh's drop_in_end) removes the run's own
// files beside sshd's config, the copy kept to put back and the directory's time, but not put's
// temporary file, which put writes there too (SSHDBeside) between its mktemp and its mv: a
// signal in that stretch (docker stop's SIGTERM, which the run traps to exit) has the trap put
// the drop-in back and leave put's file, devopsy's text in /etc/ssh/.devopsy-drop-in.XXXXXX, in
// the try and in the pieces' run, where nothing removes it again. The run's claim is that
// whatever ends it, a failure or a signal, it leaves nothing of its own there.
func TestDoorDropInLeavesNoFileOfItsOwnWhenSignalledInItsPut(t *testing.T) {
	t.Parallel()
	const admins = "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	for name, c := range map[string]struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}{
		"the try, sshd refusing another file": {refusesAnotherFile, tryRun},
		"the pieces' run":                     {`case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, dropInRun},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
			t.Fatal(err)
		}
		drop := filepath.Join(host, DoorSSHDropIn)
		write(t, drop, admins)
		// SIGTERM to the run while put sets the mode of its temporary file beside sshd's config,
		// as docker stop sends it to the container's shell.
		writeFakes(t, bin, map[string]string{"chmod": `for a; do f=$a; done
case $f in *` + SSHDBeside + `.*) kill -TERM "$PPID" ;; esac
PATH=/usr/bin:/bin exec chmod "$@"`})
		out, code := c.run(t, host, bin)
		// The control: the run ended on the signal, and its trap put the drop-in back.
		if code != 143 || readFile(drop) != admins {
			t.Fatalf("%s: the run not ended by its SIGTERM, or the drop-in not put back (%d): %q\n%s", name, code, readFile(drop), out)
		}
		if left, _ := filepath.Glob(filepath.Join(host, SSHDBeside) + ".*"); len(left) != 0 {
			t.Errorf("%s: a run ended by a signal left its own files beside sshd's config: %v\n%s", name, left, out)
		}
	}
}

// BUG (review 6): drop_in_back clears $pending first, and sets $old_kept only once its mv has
// failed; drop_in_end removes $old whenever $pending is clear and $old_kept is not. A signal
// that lands between the two (here during a put-back whose mv fails: a read-only remount, an
// immutable file) has the trap exit there: the EXIT trap puts nothing back, since $pending is
// clear, and removes the copy of the drop-in there before, since $old_kept is not set yet. The
// admin's drop-in is then nowhere on the host, devopsy's in its place, and nothing said. The
// copy kept to put back must go only once it went back, or once sshd took devopsy's.
func TestDoorDropInKeepsTheDropInBeforeWhenSignalledInItsPutBack(t *testing.T) {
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
		// mv onto the drop-in goes the first time (put's); the second (the put-back's) fails while
		// a SIGTERM reaches the run.
		mvs := filepath.Join(host, "mvs")
		writeFakes(t, bin, map[string]string{"mv": `case $# in 3) to=$3 ;; *) to=$2 ;; esac
case $to in
  ` + Quote(drop) + `)
    n=$(cat ` + Quote(mvs) + ` 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >` + Quote(mvs) + `
    if [ "$n" -ge 2 ]; then kill -TERM "$PPID"; echo "mv: cannot move to '$to': Read-only file system" >&2; exit 1; fi ;;
esac
PATH=/usr/bin:/bin exec mv "$@"`})
		out, code := c.run(t, host, bin)
		// The control: the put-back was tried, and failed.
		if n := strings.TrimSpace(readFile(mvs)); n != "2" || code == 0 {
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
			t.Errorf("%s: a signal during a failed put-back, and the admin's drop-in is nowhere on the host, devopsy's in its place (%q, exit %d):\n%s", name, readFile(drop), code, out)
		}
	}
}

// BUG (review 6): the pieces' run makes every piece's directory first (its mkdirs, sshd_config.d
// among them), before doorDropInSh, which makes sshd_config.d only when missing and removes it
// with its put-back: by then the directory is there, so on a host with none, an sshd whose
// sshd_config includes sshd_config.d/*.conf and refuses devopsy's new drop-in (an option it does
// not know) gets the drop-in removed and an empty sshd_config.d left, made now, newer than
// sshd's pid file. The read then takes sshd for behind its config (--server-info and add warn
// of it, the next setup reloads sshd for it), the very case the try's own put-back removes the
// directory for (TestDoorDropInTryPutsTheDropInBack's "no sshd_config.d").
func TestDoorPiecesScriptLeavesNoSSHDConfigDirectoryItMade(t *testing.T) {
	t.Parallel()
	now := time.Now()
	host, bin := sshdHost(t, refusesDevopsysDropIn, now.Add(-time.Hour))
	writeFakes(t, bin, map[string]string{
		"id":     `echo users`,
		"getent": `exit 0`,
		"visudo": `:`,
	})
	dir := filepath.Join(host, filepath.Dir(DoorSSHDropIn))
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(host, SSHDConfig)
	write(t, config, "Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin prohibit-password\n")
	if err := os.Chtimes(config, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The control: sshd read the config it started on.
	if h := sshdRead(t, host, bin); !h.SSHDListens || h.SSHDBehind {
		t.Fatalf("the control, an sshd started after its config: %+v", h)
	}
	cmd := exec.Command("sh", "-c", DoorPiecesScript("deploy", "/opt/bin/devopsy"), "sh", host)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	b, _ := cmd.CombinedOutput()
	out, code := string(b), cmd.ProcessState.ExitCode()
	// The control: sshd refused devopsy's drop-in, which the run removed.
	if code != RootSaid || !strings.Contains(out, "so devopsy removed it") || fileThere(filepath.Join(host, DoorSSHDropIn)) {
		t.Fatalf("the control, sshd refusing devopsy's new drop-in (%d):\n%s", code, out)
	}
	_, err := os.Lstat(dir)
	if h := sshdRead(t, host, bin); err == nil || h.SSHDBehind {
		t.Errorf("the run removed the drop-in sshd refused, and left %s, which the host had not (there: %v), the read taking sshd for behind its config: %+v\n%s", filepath.Dir(DoorSSHDropIn), err == nil, h, out)
	}
}
