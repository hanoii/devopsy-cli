package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Bug (security): the rotation's lastaction, which logrotate runs as root, gives every
// /var/log/devopsy/activity.log.* to root in the log's group and sets it 0640 through
// whatever the name is: chown and chmod follow a link. Where /var/log is another group's to
// write (Ubuntu's is root:syslog 0775, for rsyslogd's user, a member of adm), a member of that
// group moves /var/log/devopsy aside, makes its own with a log past max_size and
// activity.log.9 a link to /etc/shadow, and the next daily run makes /etc/shadow root:adm
// 0640, which adm reads: logrotate's own check is of the mode of the log's directory alone,
// never its owner nor the directory above. The setup's root run also takes a directory that
// was another user's as it is (owned-dir), links in it included.
//
// What it keeps true: the script changes only rotated files that are files, never what a
// link in the log's directory names.
func TestRotationGivesNoLinkedFileAway(t *testing.T) {
	t.Parallel()
	text := LogrotateText("deploy", "adm", 10<<20, 366, true)
	_, script, ok := strings.Cut(text, "\tlastaction\n")
	script, _, closed := strings.Cut(script, "\tendscript\n")
	if !ok || !closed {
		t.Fatalf("no lastaction script in:\n%s", text)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log", "activity.log")
	victim := filepath.Join(dir, "shadow")
	rotated := log + ".1.gz"
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{filepath.Dir(log), bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{victim, rotated} {
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(victim, log+".2"); err != nil {
		t.Fatal(err)
	}
	// chown as root's goes through: the test's user can give no file to root.
	if err := testfile.Write(filepath.Join(bin, "chown"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The log's directory in the script, however it names the rotated files in it.
	c := exec.Command("sh", "-c", strings.ReplaceAll(script, activity.Dir, filepath.Dir(log)))
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("the script: %v\n%s", err, out)
	}
	mode := func(f string) os.FileMode {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	if got := mode(rotated); got != ActivityFileMode {
		t.Errorf("the rotated file is %04o, want %04o", got, ActivityFileMode)
	}
	if got := mode(victim); got != 0o600 {
		t.Errorf("a file a link in the log's directory names went from 0600 to %04o", got)
	}
}

// Bug: the rotation's text leaves the rotated files' names to the server's
// /etc/logrotate.conf, whose options every file under /etc/logrotate.d/ inherits. Under a
// global dateext (an admin's choice on Debian and Ubuntu, the default elsewhere) logrotate
// 3.22 names them activity.log-YYYYMMDD.gz: the reader opens only activity.log.N and
// activity.log.N.gz, so --activity --since loses every rotated line without a word, and
// lastaction's activity.log.* misses them too, so they stay the deploy user's to rewrite. A
// global compresscmd with its compressext (zstd, xz) loses the same lines to the reader.
//
// What it keeps true: the text names its rotated files itself, as the reader and its own
// lastaction look for them, whatever the server's logrotate.conf sets.
func TestRotationNamesItsRotatedFilesItself(t *testing.T) {
	t.Parallel()
	text := LogrotateText("deploy", "adm", 10<<20, 366, true)
	if !strings.Contains(text, "\tnodateext\n") {
		t.Errorf("no nodateext: a global dateext names the rotated files activity.log-YYYYMMDD.gz, which neither --activity nor lastaction finds:\n%s", text)
	}
}
