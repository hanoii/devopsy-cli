package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review 6): a try ended by a signal it traps (a stop's SIGTERM, Docker restarted under
// it) ends as its own script has it end: the EXIT trap puts the drop-in back and removes the
// run's files, and the script exits 143. The apply tells what a try left by its exit code alone
// (scriptExit), takes 143 for a try cut from outside, and says "cut after its write, it left
// devopsy's drop-in in place, the one there before kept as /etc/ssh/.devopsy-drop-in.*" of a
// host the try left as it found it, the admin's drop-in in place and no such file beside it.
// Only a try that could not run its end (its container killed) may have left its write; one
// that ran it changed nothing, and says what it could not put back itself.
func TestProjectUsersSetupSaysNothingChangedOfATryItsOwnEndPutBack(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	admins := text + "Foo yes\n"
	write(t, dropIn, admins, 0o644)
	// sshd refuses its config, and the try's script gets a SIGTERM while sshd checks devopsy's
	// drop-in: sshd -t, which only the try reaches, signals the script that runs it, the highest
	// process up from sshd with the try's text (a shell may run sshd in a subshell, a fork with
	// the same arguments), as in TestProjectUsersSetupSaysNothingChangedOnlyOfATryItSawEnd.
	signalled := filepath.Join(host, "signalled")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if [ "$1" = -t ]; then
  try() { case $(ps -ww -o args= -p "$1") in *`+remote.DoorDropInTakes+`*) ;; *) return 1 ;; esac; }
  p=$PPID
  while up=$(ps -o ppid= -p "$p" | tr -d ' ') && try "$up"; do p=$up; done
  ! try "$p" || { kill -TERM "$p" && : >`+remote.Quote(signalled)+`; }
  exit 255
fi
echo "`+remote.DoorSSHDropIn+`: line 14: Bad configuration option: Foo" >&2
exit 255
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	left, _ := filepath.Glob(filepath.Join(host, remote.SSHDBeside) + ".*")
	// The control: the try was signalled after its write, and its end left the host as it was.
	if code != 1 || !fileExists(signalled) || readString(dropIn) != admins || len(left) != 0 || fileExists(space) {
		t.Fatalf("the control, a try signalled after its write, its end putting the drop-in back (%d), signalled %v, the drop-in %q, left %v:\n%s",
			code, fileExists(signalled), readString(dropIn), left, out)
	}
	if !strings.Contains(out, "devopsy: "+nothingChanged+"\n") {
		t.Errorf("the try's own end put the admin's drop-in back and left nothing beside it, and the setup does not say nothing was changed (%d):\n%s", code, out)
	}
}
