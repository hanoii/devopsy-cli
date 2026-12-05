package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review round 2, Opus): the door's pieces' read (DoorPiecesRead) and run (sshdTake) tell
// a live sshd from a pid file left behind by its /proc entry (sshdPidFile's [ -d /proc/$spid ]),
// which a host whose /proc hides other users' processes hides from them: hidepid=invisible with
// gid=devopsy-proc, as the setup's own process hiding mounts it, the step before the pieces' run,
// on a first setup too. A root in the util image's container has Docker's default capabilities,
// fewer than sshd's, and is in no group /proc names, so the kernel shows it no /proc/<pid> of
// sshd's (checked on a 7.2 kernel: hidepid=invisible,gid=990 hides a root process with every
// capability from a root with Docker's default set, and shows it once CAP_SYS_PTRACE is added;
// AppArmor's docker-default, whose ptrace rule names only its own peers, may refuse it on Debian
// and Ubuntu as well, which this fake does not model). sshd then reads as listening nowhere: the
// setup writes the drop-in, reloads nothing, says nothing of it and calls the server ready, and a
// later setup, --server-info and add never see an sshd behind; after a first setup no project
// user logs in until sshd starts again. The fake docker here shows a root run /proc as the
// kernel does: sshd's entry hidden while /proc's mount says hidepid with a gid, unless the run
// adds SYS_PTRACE.
func TestProjectUsersSetupReloadsAnSSHDTheProcHidingHides(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\n[ \"$1\" != -T ] || echo 'pidfile /run/sshd.pid'\n", 0o755)
	old := func() {
		write(t, pid, "4242\n", 0o644)
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(pid, past, past); err != nil {
			t.Fatal(err)
		}
	}
	old()
	// systemd's ssh.service runs that sshd, as in TestProjectUsersSetupReloadsSSHD; a reload has
	// sshd write its pid file again.
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=cron.service\nMainPID=10\n\nId=ssh.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "reload ssh.service") touch -t 209901010000 `+remote.Quote(pid)+` ;;
  *) exec "$(dirname "$0")/systemctl-real" "$@" ;;
esac
`, 0o755)
	// /proc as a root run sees it: sshd's entry there unless /proc hides processes for a group
	// and the run has no SYS_PTRACE.
	write(t, filepath.Join(bin, "docker-real"), readString(filepath.Join(bin, "docker")), 0o755)
	replaceFake(t, filepath.Join(bin, "docker"), `#!/bin/sh
h=$`+remote.HostRootEnv+`
case " $* " in
  *" chroot /host "*)
    if grep -q '^proc /proc .*gid=.*hidepid=invisible' "$h/proc/mounts" 2>/dev/null && case " $* " in *" --cap-add SYS_PTRACE "*) false ;; *) true ;; esac; then
      rm -rf "$h/proc/4242"
    else
      mkdir -p "$h/proc/4242"
    fi ;;
esac
exec "$(dirname "$0")/docker-real" "$@"
`)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the setup hid /proc before the door's pieces, as on any first setup.
	if code != 0 || !strings.Contains(out, "devopsy: hid each user's processes from the others") || !strings.Contains(out, "devopsy: wrote "+remote.DoorSSHDropIn+"\n") {
		t.Fatalf("a first setup (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "devopsy: reloaded sshd (ssh.service), which now reads "+remote.DoorSSHDropIn+"\n") {
		t.Errorf("a first setup that hid /proc wrote sshd's drop-in and reloaded no sshd:\n%s", out)
	}
	// An sshd behind its drop-in on a host already hiding processes: the read sees none.
	old()
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || !strings.Contains(out, "sshd has not read "+remote.DoorSSHDropIn+" since it changed: devopsy reloads it\n") ||
		!strings.Contains(out, "devopsy: reloaded sshd (ssh.service), which now reads "+remote.DoorSSHDropIn+"\n") {
		t.Errorf("an sshd behind on a host hiding processes, not seen (%d):\n%s", code, out)
	}
}

// BUG (review round 2, Opus): the pieces' read runs sshd -T where sshd's privilege separation
// directory may not be yet (/run/sshd, which a socket's sshd not started yet has not made: the
// pieces' run makes it before its own sshd -t for that reason), and since round 1 reads that
// failure as sshd refusing its config. The setup then refuses the door on the host, its fix an
// sshd -t that fails the same way, though its own run would put the pieces, and --server-info
// warns that sshd's next start ends every new login, though that start makes the directory first.
func TestProjectUsersSetupPutsThePiecesBeforeSSHDMadeItsDirectory(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// sshd as OpenSSH checks its config as root: refused with no /run/sshd.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
[ -d "$`+remote.HostRootEnv+`/run/sshd" ] || { echo "Missing privilege separation directory: /run/sshd" >&2; exit 255; }
[ "$1" != -T ] || echo 'pidfile /run/sshd.pid'
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || strings.Contains(out, "sshd refuses its config") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Errorf("a setup before sshd made its directory (%d):\n%s", code, out)
	}
}

// BUG (review round 2, Opus): a config sshd refuses stops the door on the host whatever file sshd
// refuses (readPieces), devopsy's own drop-in included. A drop-in edited by hand into one sshd
// refuses is then never written again, though a piece edited by hand is written again (docs/
// project-users.md), and the pieces' run checks the drop-in it writes with sshd -t, putting the
// old one back on a refusal. The refusal's reason, that sshd ends on its next start whatever
// devopsy does, does not hold where devopsy's own text is what sshd would take.
func TestProjectUsersSetupWritesAgainADropInSSHDRefuses(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	var drop remote.DoorPiece
	for _, p := range remote.DoorPieces(me.Username, self) {
		if p.Path == remote.DoorSSHDropIn {
			drop = p
		}
	}
	// devopsy's drop-in with a line added by hand that sshd refuses; sshd takes the rest.
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, dropIn, drop.Text+"Foo yes\n", 0o644)
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if grep -q '^Foo' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo "`+remote.DoorSSHDropIn+` line 20: Bad configuration option: Foo" >&2
  exit 255
fi
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || readString(dropIn) != drop.Text {
		t.Errorf("a setup over its own drop-in edited into one sshd refuses (%d):\n%s", code, out)
	}
}

// BUG (review round 2, Opus): the read and put judge a piece that is a link apart. put keeps a
// link whose file has devopsy's text as it is, that file's mode included (a file devopsy may not
// own: hostPut's "a link's file keeps its mode"); the read follows the link for the mode too
// (DoorPiecesRead's find -L -perm) and calls the piece stale. The setup then plans to write it at
// every run, writes nothing and fails on what it applied not holding, and add refuses for the
// pieces with the setup as its fix: no way through but the admin replacing the link.
func TestProjectUsersSetupJudgesALinkedPieceAsItPutsIt(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	var keys remote.DoorPiece
	for _, p := range remote.DoorPieces(me.Username, self) {
		if p.Path == remote.DoorKeysCommand {
			keys = p
		}
	}
	// The keys command a link to a file of devopsy's text in another mode.
	target := filepath.Join(host, "opt", "devopsy-keys")
	write(t, target, keys.Text, 0o700)
	if err := os.MkdirAll(filepath.Join(host, filepath.Dir(remote.DoorKeysCommand)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(host, remote.DoorKeysCommand)); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 {
		t.Errorf("a setup over a linked keys command in another mode (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || strings.Contains(out, remote.DoorKeysCommand) {
		t.Errorf("a second setup over that link (%d):\n%s", code, out)
	}
}
