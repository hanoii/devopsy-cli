package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Bug (review round 2): the activity log's root run judges the log before the log's directory
// is closed to other users. safe_path walks the directories above activity.Dir and never reads
// the directory's own write bits, and the run takes any directory that is root's, to put its
// mode back: in one others may write (root's, mode 0777 or a group's to write), another user
// swaps the log for a link between the run's judgment of the log (a file of its own) and its
// chmod of the directory, and the run's chown and chmod of the log follow the link. Tried with
// the real script as root on Debian 13: a user with nothing but that directory's write bit
// had a root file of mode 0600 handed to the deploy user in adm, 0640, in 13 runs of 40.
//
// Here the fake chmod stands for that user: as the run closes the directory, still theirs to
// write, it swaps the log for a link to a file the run must never touch.
func TestActivityRootScriptTakesNoNamePlantedInADirectoryOthersWrite(t *testing.T) {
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
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("a file that a link planted in the log's directory names went from 0600 to %04o: the run judged the log, then closed its directory, then acted on the name (%v):\n%s", got, err, out)
	}
}
