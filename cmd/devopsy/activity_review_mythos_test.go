package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Bug: the rotation's text is written from a flag the deploy user could not read. activityRead
// asks lsattr of a log that is wrong (FileWrong) too, and lsattr opens the file: on a log the
// deploy user may not open (root's 0600 after a restore, the deploy user's before of a server
// whose deploy user changed) it fails, which reads as a filesystem that keeps no flag. The
// rotation is then put without its chattr lines in the same run that gives the log back and
// sets its flag, so the check after the apply fails ("still differs from what devopsy
// writes"), and until the next --server-setup logrotate cannot rename an append-only log.
//
// What it keeps true: whether the rotation lifts and sets the flag follows what the log's
// filesystem keeps, whatever the log's owner or mode before the run puts them back.
func TestServerSetupRotationKeepsTheFlagOfALogItCannotOpen(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// lsattr as e2fsprogs': it opens the file to read its flags.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "lsattr"), `#!/bin/sh
[ -r "$2" ] || { echo "lsattr: Permission denied While reading flags on $2" >&2; exit 1; }
if [ -e "$DEVOPSY_INTERNAL_HOST_ROOT/append-only" ]; then echo "-----a---------------- $2"; else echo "---------------------- $2"; fi
`)
	log := filepath.Join(host, activity.Path)
	if err := os.Chmod(log, 0); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || modeOf(log) != 0o640 || !fileExists(filepath.Join(host, "append-only")) {
		t.Errorf("a log put back (%d):\n%s", code, out)
	}
	if rotation := readString(filepath.Join(host, setup.LogrotateFile)); !strings.Contains(rotation, "chattr -a") || !strings.Contains(rotation, "chattr +a") {
		t.Errorf("the rotation of an append-only log lifts and sets no flag:\n%s", rotation)
	}
}

// Bug: a server where the flag reads and cannot be set never ends its setup. Whether the log
// goes without the flag is judged by lsattr reading it, and the root run's own noflag line is
// forgotten: where chattr +a is refused on a filesystem that keeps the flag (a server that is
// an unprivileged container, whose root has no CAP_LINUX_IMMUTABLE in the kernel's eyes; a
// mount that reads flags and sets none), the run says the log goes without it, then the check
// after the apply fails on "is not append-only", at every --server-setup, and --upgrade never
// notes its version.
//
// What it keeps true: a log whose flag cannot be set goes without it, said as info, never a
// failure, and a second run finds nothing to change.
func TestServerSetupGoesWithoutAFlagItCannotSet(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), `#!/bin/sh
echo "chattr $*" >>"$DEVOPSY_INTERNAL_HOST_ROOT/chattr.log"
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 0 || !fileExists(filepath.Join(host, activity.Path)) {
		t.Errorf("a flag chattr refuses (%d):\n%s", code, out)
	}
	// A second run asks chattr nothing more: the log goes without the flag.
	asked := readString(filepath.Join(host, "chattr.log"))
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || readString(filepath.Join(host, "chattr.log")) != asked {
		t.Errorf("a second run (%d):\n%s", code, out)
	}
}

// Bug: W0016 outlives what it warns of, and its fix does not end it. The count of lines not
// taken goes only when a later line goes through, and a --server-setup with nothing to change
// writes none: after a disk full for a moment, --server-info warns that the log takes no lines
// while it takes them, through the --server-setup its fix names, until the next command that
// happens to write a line (today the next upgrade's apply).
//
// What it keeps true: once the log takes lines again, the warning's own fix ends the warning.
func TestActivityUnwrittenEndsWithItsFix(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// A line the log did not take, the log taking lines again since.
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "x", 0o600)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "W0016") {
		t.Fatalf("no W0016 with a line counted:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("its fix (%d):\n%s", code, out)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, "W0016") {
		t.Errorf("W0016 after its fix, on a log that takes lines:\n%s", out)
	}
}
