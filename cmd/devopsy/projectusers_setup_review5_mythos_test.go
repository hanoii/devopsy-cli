package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review 5): on a host with systemd, a drop-in sshd refuses is written again and sshd then
// reloaded, with no word of a reload before the setup asks: the plan's line for it lost its
// "then reloads sshd if sshd takes it" when the try came in, and the note before the question
// goes by an sshd that listens, which the read cannot tell while sshd refuses its config. The
// user doc says the setup says a reload before it asks, since sshd then also reads every other
// change to its config it had not read yet. With no terminal the setup stops at its question,
// so what it printed then is what it says before it asks.
func TestProjectUsersSetupSaysBeforeItAsksTheReloadOfADropInSSHDRefuses(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	s, host, space := doorSetupServer(t)
	listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
	// An sshd that listens and refuses its config while devopsy's drop-in holds a line of the
	// admin's.
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, dropIn, text+"Foo yes\n", 0o644)
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if grep -q '^Foo' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo "`+remote.DoorSSHDropIn+`: line 14: Bad configuration option: Foo" >&2
  exit 255
fi
[ "$1" != -T ] || echo 'pidfile /run/sshd.pid'
`, 0o755)
	asked, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space)
	// The control: the setup showed its plan and stopped at its question, nothing changed.
	if code != 1 || !strings.Contains(asked, "asks first, and there is no terminal to ask at") || !strings.Contains(asked, remote.SSHDRefusesMsg(remote.DoorSSHDropIn)) || readString(dropIn) == text {
		t.Fatalf("the control, a setup stopped at its question (%d):\n%s", code, asked)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: sshd takes devopsy's drop-in, and the run reloads it.
	if code != 0 || readString(dropIn) != text || sshdReloads(host) != 1 {
		t.Fatalf("the control, a refused drop-in written again and sshd reloaded (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if !strings.Contains(asked, "reload") {
		t.Errorf("the setup reloads sshd once sshd takes its drop-in, and said nothing of a reload before it asked:\n%s", asked)
	}
}
