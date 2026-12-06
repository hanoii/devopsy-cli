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

// BUG (review 5): a first setup of a server whose sshd refuses its config has no drop-in of
// devopsy's there, so what sshd refuses is another file, with nothing for sshd's check to
// decide; the facts took that for a refusal of every step (setup.RefusalSSHD) until the try
// came in. Now every step goes in the facts, the operator is asked to apply a plan no apply can
// make, and the apply writes devopsy's drop-in into sshd's config as root and removes it, to
// learn what the read already said: a drop-in that is not there is not what sshd refuses.
func TestProjectUsersSetupTriesNoDropInWhereSSHDRefusesWithNone(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	const refusal = "/etc/ssh/sshd_config.d/zz-bogus.conf: line 1: Bad configuration option: Bogus"
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \""+refusal+"\" >&2\nexit 255\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space)
	// The control: the setup fails with what sshd said, the server as it was.
	if code != 1 || !strings.Contains(out, remote.SSHDRefusesMsg(refusal)) || fileExists(space) {
		t.Fatalf("the control, a first setup with sshd refusing its config (%d):\n%s", code, out)
	}
	if strings.Contains(out, "asks first") {
		t.Errorf("the setup asks to apply a plan that sshd's config stops whole (%d):\n%s", code, out)
	}
	s.logs()
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	docker, _ := s.logs()
	// The control: the pieces were read as root, the host's root read-only.
	if code != 1 || !strings.Contains(docker, " -v /:/host:ro --pull never ") {
		t.Fatalf("the control, a first setup with --yes (%d):\n%s\n%s", code, out, docker)
	}
	if strings.Contains(docker, " -v /:/host --pull never ") {
		t.Errorf("a first setup that sshd's config stops wrote the host as root, with no drop-in there whose file sshd's check could decide (%d):\n%s", code, out)
	}
}

// BUG (review 5): the apply says "nothing was changed" after any try that does not say sshd
// takes its config, whatever ended it: a try cut after it wrote devopsy's drop-in (its
// container killed: out of memory, Docker stopping) leaves devopsy's drop-in in place of the
// admin's, the admin's copy beside sshd's config, and devopsy saying nothing was changed, which
// it did not see. Only the try's own exits (a refusal said, a put not written) are ones it
// knows changed nothing.
func TestProjectUsersSetupSaysNothingChangedOnlyOfATryItSawEnd(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	admins := text + "Foo yes\n"
	write(t, dropIn, admins, 0o644)
	// sshd refuses its config, and the try's root run is killed while sshd checks devopsy's
	// drop-in: sshd -t, which only the try reaches, kills the script that runs it, the highest
	// process up from sshd with the try's text (a shell may run sshd in a subshell, a fork with
	// the same arguments).
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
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
	// The control: the setup failed, its try cut with devopsy's drop-in in place of the admin's.
	if code != 1 || readString(dropIn) != text || fileExists(space) {
		t.Fatalf("the control, a try cut after its write (%d), the drop-in %q:\n%s", code, readString(dropIn), out)
	}
	if strings.Contains(out, "devopsy: "+nothingChanged+"\n") {
		t.Errorf("the try was cut with devopsy's drop-in in place of the admin's, and the setup says nothing was changed (%d):\n%s", code, out)
	}
}
