package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review4DropIn is the text of sshd's drop-in as the setup writes it on the test's server.
func review4DropIn(t *testing.T) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range remote.DoorPieces(me.Username, self) {
		if p.Path == remote.DoorSSHDropIn {
			return p.Text
		}
	}
	t.Fatal("no drop-in among the door's pieces")
	return ""
}

// BUG (review round 4, Mythos): the setup tells whose file sshd refuses by how the read's one
// line starts (dropInRefused: devopsy's drop-in, so the run writes it again, else every step
// is refused), and that line is the first sshd printed, which is a notice wherever sshd_config
// still holds an option OpenSSH dropped: "<file> line N: Deprecated option <name>" comes on
// every run, before what sshd refuses (OpenSSH 10.5p1 by hand: "<file> line 1: Deprecated
// option UsePrivilegeSeparation", then "<file> line 2: unsupported option "maybe".", exit
// 255). On such a server a drop-in edited by hand into a line sshd refuses is never written
// again: the setup refuses every step with "sshd refuses its config: /etc/ssh/sshd_config line
// 5: Deprecated option UsePrivilegeSeparation", a line sshd takes, and its fix sends the admin
// to that file. Without the notice the same drop-in is replaced, as internals/door.md says.
func TestProjectUsersSetupWritesAgainARefusedDropInAfterSSHDsNotice(t *testing.T) {
	t.Parallel()
	text := review4DropIn(t)
	// The line the admin added is the drop-in's last.
	refusal := remote.DoorSSHDropIn + ` line 14: unsupported option "maybe".`
	for name, notice := range map[string]string{
		"the control, no notice": "",
		"a notice first":         `echo "/etc/ssh/sshd_config line 5: Deprecated option UsePrivilegeSeparation" >&2` + "\n",
	} {
		s, host, space := doorSetupServer(t)
		dropIn := filepath.Join(host, remote.DoorSSHDropIn)
		write(t, dropIn, text+"\tPermitUserRC maybe\n", 0o644)
		// sshd says its notice on every run, and refuses the drop-in while it holds the line.
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
`+notice+`if grep -q 'PermitUserRC maybe' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo '`+refusal+`' >&2
  exit 255
fi
`, 0o755)
		out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		if code != 0 || readString(dropIn) != text {
			if notice == "" {
				t.Fatalf("%s: a setup over its own drop-in edited into one sshd refuses (%d):\n%s", name, code, out)
			}
			t.Errorf("%s: a setup over its own drop-in edited into one sshd refuses, on a server whose sshd_config holds an option sshd only notes (%d):\n%s", name, code, out)
		}
	}
}

// BUG (review round 4, Mythos): the plan's line for a drop-in sshd refuses says "devopsy
// writes its drop-in, then reloads sshd if sshd takes it, else puts the old one back and
// fails" whatever the host's init (doorItemLines, under no f.Reloads()), and on a host with no
// systemd the run reloads nothing: it writes the drop-in and warns that devopsy reloads sshd
// only through systemd. Rounds 2 and 3 took the same promise out of the setup's note and its
// line for an sshd behind (TestProjectUsersSetupPromisesNoReloadItCannotDo); this line, new
// with round 3's fix, makes it again.
func TestProjectUsersSetupPromisesNoReloadOfARefusedDropInItCannotDo(t *testing.T) {
	t.Parallel()
	// The plan's line with systemd ends here; with none it goes on to leave the reload to the admin.
	const promise = "changes nothing unless sshd takes its config with it\n"
	text := review4DropIn(t)
	// setup is a first setup of a server whose sshd listens and refuses its config while
	// devopsy's drop-in holds a line of the admin's.
	setup := func(systemd bool) (out string, code int, host, dropIn string) {
		t.Helper()
		s, host, space := doorSetupServer(t)
		bin := filepath.Join(filepath.Dir(s.root), "bin")
		listeningSSHD(t, host, bin)
		if !systemd {
			// No /run/systemd/system, and a systemctl that cannot reach one.
			if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho 'System has not been booted with systemd as init system (PID 1).' >&2\nexit 1\n", 0o755)
		}
		dropIn = filepath.Join(host, remote.DoorSSHDropIn)
		write(t, dropIn, text+"Foo yes\n", 0o644)
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if grep -q '^Foo' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo "`+remote.DoorSSHDropIn+`: line 14: Bad configuration option: Foo" >&2
  exit 255
fi
[ "$1" != -T ] || echo 'pidfile /run/sshd.pid'
`, 0o755)
		out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		return out, code, host, dropIn
	}
	// The control, with systemd: these are the words, and devopsy does what they say.
	if out, code, host, dropIn := setup(true); code != 0 || !strings.Contains(out, promise) || readString(dropIn) != text || sshdReloads(host) != 1 {
		t.Fatalf("the control, a refused drop-in with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	out, code, host, dropIn := setup(false)
	// The control: the drop-in is written again, and the run says who reloads sshd.
	if readString(dropIn) != text || sshdReloads(host) != 0 || !strings.Contains(out, "devopsy reloads it only through systemd, which is not this host's init") {
		t.Fatalf("a refused drop-in with no systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if strings.Contains(out, promise) {
		t.Errorf("with no systemd, the setup says it reloads sshd once sshd takes its drop-in, then does not (%d):\n%s", code, out)
	}
}
