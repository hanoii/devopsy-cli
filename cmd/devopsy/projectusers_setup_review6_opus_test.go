package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// BUG (review 6): the apply tells what the try changed by the try's exit code alone
// (scriptExit), never by what the try said or did: a put-back that fails exits RootSaid after
// the try's own error, that devopsy's drop-in is in place and the one there before kept beside
// sshd's config, and the apply then says nothing was changed; and the try's own failure under
// set -e before its write (a directory where the drop-in goes, which cp will not copy aside
// without -r; a full disk, a read-only /etc) exits 1, its EXIT trap having left the host as it
// was, and the apply says it was cut from outside, naming devopsy's drop-in left in place and
// a copy kept that are not there. What the try left is the try's to say, by its own lines.
func TestProjectUsersSetupSaysWhatTheTryLeftByWhatItDid(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	admins := text + "Foo yes\n"
	refusing := "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n"
	// A put-back that fails: mv onto the drop-in goes the first time (put's), not the second.
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, dropIn, admins, 0o644)
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), refusing, 0o755)
	mvs := filepath.Join(host, "mvs")
	write(t, filepath.Join(host, "usr", "sbin", "mv"), `#!/bin/sh
case $# in 3) to=$3 ;; *) to=$2 ;; esac
case $to in
  `+remote.Quote(dropIn)+`)
    n=$(cat `+remote.Quote(mvs)+` 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >`+remote.Quote(mvs)+`
    [ "$n" -lt 2 ] || { echo "mv: cannot move to '$to': Read-only file system" >&2; exit 1; } ;;
esac
PATH=/usr/bin:/bin exec mv "$@"
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	kept := false
	_ = filepath.WalkDir(filepath.Join(host, "etc", "ssh"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != dropIn && d.Type().IsRegular() && readString(p) == admins {
			kept = true
		}
		return nil
	})
	// The control: the try's put-back failed, devopsy's drop-in in place, the admin's kept aside.
	if code != 1 || readString(dropIn) != text || !kept || fileExists(space) {
		t.Fatalf("the control, a try whose put-back failed (%d), the drop-in %q, the admin's kept %v:\n%s", code, readString(dropIn), kept, out)
	}
	if strings.Contains(out, "devopsy: "+nothingChanged+"\n") {
		t.Errorf("the try left devopsy's drop-in in place of the admin's, as it said, and the setup says nothing was changed (%d):\n%s", code, out)
	}

	// The try's own failure before its write: a directory where the drop-in goes.
	s, host, space = doorSetupServer(t)
	dropIn = filepath.Join(host, remote.DoorSSHDropIn)
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), refusing, 0o755)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	left, _ := filepath.Glob(filepath.Join(host, remote.SSHDBeside) + ".*")
	// The control: the try failed, the host as it was, nothing of the try's left.
	if fi, err := os.Lstat(dropIn); code != 1 || err != nil || !fi.IsDir() || len(left) != 0 || fileExists(space) {
		t.Fatalf("the control, a try over a directory where the drop-in goes (%d), left %v:\n%s", code, left, out)
	}
	if !strings.Contains(out, "devopsy: "+nothingChanged+"\n") {
		t.Errorf("the try ended on its own failure and left the host as it was, and the setup says it was cut, devopsy's drop-in left in place (%d):\n%s", code, out)
	}
}

// BUG (review 6): a pieces' run cut from outside (its container killed: out of memory, Docker
// stopping) after it wrote devopsy's drop-in over the admin's, before sshd's check took it,
// leaves devopsy's drop-in, unchecked by sshd, and the admin's kept beside sshd's config
// (SSHDBeside), and says neither: "devopsy could not put the door's pieces as root" and the
// signal alone. A try cut the same way names where the one there before is kept
// (TestProjectUsersSetupSaysNothingChangedOnlyOfATryItSawEnd); door.md has the drop-in "kept
// beside sshd's config, said, when it cannot go back". The same cut, said one way in one run and
// not at all in the other.
func TestProjectUsersSetupSaysWhereACutPiecesRunKeptTheDropIn(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	admins := "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	write(t, dropIn, admins, 0o644)
	// sshd takes its config at the read; its check after the pieces' run wrote devopsy's
	// drop-in kills that run's script, the highest process up from sshd with the pieces' text
	// (sshdTake's pid_same, in no other run).
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if [ "$1" = -t ]; then
  pieces() { case $(ps -ww -o args= -p "$1") in *pid_same*) ;; *) return 1 ;; esac; }
  p=$PPID
  while up=$(ps -o ppid= -p "$p" | tr -d ' ') && pieces "$up"; do p=$up; done
  ! pieces "$p" || kill -9 "$p"
  exit 255
fi
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	kept := false
	_ = filepath.WalkDir(filepath.Join(host, "etc", "ssh"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != dropIn && d.Type().IsRegular() && readString(p) == admins {
			kept = true
		}
		return nil
	})
	// The control: the run was cut after its write, devopsy's drop-in in place, the admin's kept.
	if code != 1 || readString(dropIn) != text || !kept {
		t.Fatalf("the control, a pieces' run cut after its drop-in's write (%d), the drop-in %q, the admin's kept %v:\n%s", code, readString(dropIn), kept, out)
	}
	if !strings.Contains(out, remote.SSHDBeside) {
		t.Errorf("a pieces' run cut after writing devopsy's drop-in over the admin's, kept beside sshd's config, and the setup says nothing of where (%d):\n%s", code, out)
	}
}

// BUG (review 6): what a cut try or pieces' run leaves beside sshd's config (the drop-in there
// before, kept to put back, and the run's own mark of sshd_config.d's time) is said once, by
// a glob, to an operator whose session may be gone with the run, and never again: the next
// setup takes the apply lock, finds devopsy's drop-in in place, applies, and calls the server
// ready with those files still in /etc/ssh, the admin's drop-in among them, unnamed. What a
// cut session leaves is to be settled, or at least said, by whatever takes the lock next
// (Principles), never left for an admin to log in and guess which /etc/ssh/.devopsy-drop-in.*
// is which; the detail a cut run says fixes the symptom of one session.
func TestProjectUsersSetupSettlesWhatACutTryLeftBesideSSHD(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, dropIn, text+"Foo yes\n", 0o644)
	// The try cut while sshd checks devopsy's drop-in, as in
	// TestProjectUsersSetupSaysNothingChangedOnlyOfATryItSawEnd.
	sshd := filepath.Join(host, "usr", "sbin", "sshd")
	write(t, sshd, `#!/bin/sh
if [ "$1" = -t ]; then
  try() { case $(ps -ww -o args= -p "$1") in *`+remote.DoorDropInTakes+`*) ;; *) return 1 ;; esac; }
  p=$PPID
  while up=$(ps -o ppid= -p "$p" | tr -d ' ') && try "$up"; do p=$up; done
  ! try "$p" || kill -9 "$p"
  exit 255
fi
echo "`+remote.DoorSSHDropIn+`: line 14: Bad configuration option: Foo" >&2
exit 255
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	left, _ := filepath.Glob(filepath.Join(host, remote.SSHDBeside) + ".*")
	// The control: the try cut after its write, its files left beside sshd's config.
	if code != 1 || readString(dropIn) != text || len(left) == 0 {
		t.Fatalf("the control, a try cut after its write (%d), left %v:\n%s", code, left, out)
	}
	// sshd takes its config with devopsy's drop-in now in place; the next setup takes the lock.
	write(t, sshd, "#!/bin/sh\nexit 0\n", 0o755)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	left, _ = filepath.Glob(filepath.Join(host, remote.SSHDBeside) + ".*")
	var unsaid []string
	for _, l := range left {
		if !strings.Contains(out, strings.TrimPrefix(l, host)) {
			unsaid = append(unsaid, strings.TrimPrefix(l, host))
		}
	}
	if len(unsaid) > 0 {
		t.Errorf("the setup after a cut try (%d) left devopsy's own files beside sshd's config, the admin's drop-in among them, neither settled nor named: %v\n%s", code, unsaid, out)
	}
}

// BUG (review 6): something other than a file or a link where sshd's drop-in goes (a
// directory) reads as a drop-in that differs ("other"), and the plan shows the pieces going,
// the drop-in among the files that differ, nothing refused; the pieces' run then writes the
// sudo rules, the keys command and the links, and fails at doorDropInSh's cp, which copies no
// directory aside without -r, saying only that it could not put the pieces: the apply is not
// what the plan showed, and changed the host halfway before a failure its facts could have
// refused, as they refuse a real docker where the door's goes before anything is written.
func TestProjectUsersSetupPlansNoDropInItCannotWrite(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	f := doorFactsOf(t, s, space)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	fi, err := os.Lstat(dropIn)
	written := err == nil && fi.Mode().IsRegular() && readString(dropIn) == doorPieceText(t, remote.DoorSSHDropIn)
	if !written && fileExists(filepath.Join(host, remote.DoorSudoers)) {
		t.Errorf("the facts let the pieces go over a directory where sshd's drop-in goes (pieces go: %v), and the apply wrote the sudo rules, then failed on the drop-in (%d):\n%s", f.Goes(setup.StepPieces), code, out)
	}
}
