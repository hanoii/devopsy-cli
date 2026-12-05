package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// listeningSSHD gives a setup server's host an sshd that listens, run by systemd's ssh.service,
// its pid file older than anything written from now on; old sets that again (an sshd that has
// not read what was written since). A reload has sshd write its pid file again and is counted
// in the host's reloads file (sshdReloads).
func listeningSSHD(t *testing.T, host, bin string) (old func()) {
	t.Helper()
	pid := filepath.Join(host, "run", "sshd.pid")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\n[ \"$1\" != -T ] || echo 'pidfile /run/sshd.pid'\n", 0o755)
	old = func() {
		t.Helper()
		write(t, pid, "4242\n", 0o644)
		// The sshd of the pid file runs.
		if err := os.MkdirAll(filepath.Join(host, "proc", "4242"), 0o755); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(pid, past, past); err != nil {
			t.Fatal(err)
		}
	}
	old()
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=cron.service\nMainPID=10\n\nId=ssh.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "reload ssh.service") echo reload >>`+remote.Quote(filepath.Join(host, "reloads"))+`; touch -t 209901010000 `+remote.Quote(pid)+` ;;
  *) exec "$(dirname "$0")/systemctl-real" "$@" ;;
esac
`, 0o755)
	return old
}

// sshdReloads is how many times listeningSSHD's systemd reloaded sshd on host.
func sshdReloads(host string) int {
	return strings.Count(readString(filepath.Join(host, "reloads")), "reload")
}

// doorFactsOf are the facts the server's devopsy prints for --project-users setup (its facts
// step, with args), read from the step's own line among what it says.
func doorFactsOf(t *testing.T, s *syncSetup, args ...string) setup.DoorFacts {
	t.Helper()
	out, code := s.run(nil, append([]string{remote.ProjectUsersFlag, "setup", "facts"}, args...)...)
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "{") {
			var f setup.DoorFacts
			if err := json.Unmarshal([]byte(l), &f); err != nil {
				t.Fatalf("the facts: %v\n%s", err, out)
			}
			return f
		}
	}
	t.Fatalf("no facts (%d):\n%s", code, out)
	return setup.DoorFacts{}
}

// BUG (review round 2, Mythos): with a Docker refused as not this host's (or one that does not
// answer), readDoorSetup reads no piece (round 1's fix: no root run through such a Docker) and
// leaves neither a fact nor a refusal of the pieces, and doorSetupEntries takes "no piece
// differs" for "every piece is in place": the setup's table says "the door's sudo rules,
// sshd's drop-in, keys command and links are as this devopsy writes them" of a server that
// has none of them, which devopsy never looked at. What it did not read it cannot say.
func TestProjectUsersSetupSaysNoPiecesInPlaceItNeverRead(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=seccomp"]}`, 0o644)
	f := doorFactsOf(t, s, space)
	// The control: no piece was read, and the host has none.
	if slices.ContainsFunc(f.Files, func(x setup.FileFact) bool { return x.Item == setup.ItemPieces }) || fileExists(filepath.Join(host, remote.DoorSudoers)) {
		t.Fatalf("the pieces were read, or are there: %+v", f.Files)
	}
	for _, e := range doorSetupEntries(f) {
		if e.Key == setup.ItemPieces && e.Level == remote.StatusInfo {
			t.Errorf("the pieces, never read and not there, said as in place: %q", e.Lines)
		}
	}
}

// BUG (review round 2, Mythos): on a host with no systemd, where the pieces' step goes since
// round 1, the setup still says it reloads sshd, twice: its note before the question ("devopsy
// reloads sshd through systemd once its drop-in is in place: open sessions stay"), right under
// its own error that systemd is not this host's init, and the plan's line of an sshd behind
// ("...: devopsy reloads it"). The pieces' run can only fail there (sshdTake finds no service
// through a systemctl that is not there), so each run asks to apply a reload that ends on
// "sshd runs under no service devopsy found", exit 1, until the admin reloads sshd by hand;
// --server-info's and add's fix for an sshd behind is that same setup (sshdReloadFix). The
// facts know there is no systemd (setup.RefusalSystemd) and the words do not follow them.
func TestProjectUsersSetupPromisesNoReloadItCannotDo(t *testing.T) {
	t.Parallel()
	const note = "devopsy reloads sshd through systemd once its drop-in is in place"
	planned := "sshd has not read " + remote.DoorSSHDropIn + " since it changed: devopsy reloads it"
	// The control, with systemd: these are the words, and devopsy does what they say.
	s, host, space := doorSetupServer(t)
	old := listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 || !strings.Contains(out, note) || sshdReloads(host) != 1 {
		t.Fatalf("the control, a first setup with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	old()
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes"); code != 0 || !strings.Contains(out, planned) || sshdReloads(host) != 2 {
		t.Fatalf("the control, an sshd behind with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	// No systemd: no /run/systemd/system, and a systemctl that cannot reach one.
	s, host, space = doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	listeningSSHD(t, host, bin)
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho 'System has not been booted with systemd as init system (PID 1).' >&2\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the setup said there is no systemd, and put the pieces all the same.
	if !strings.Contains(out, "systemd is not this host's init") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("a first setup with no systemd (%d):\n%s", code, out)
	}
	if strings.Contains(out, note) {
		t.Errorf("with no systemd, the setup says it reloads sshd through systemd, then cannot (%d):\n%s", code, out)
	}
	// Again, sshd still behind the drop-in the first run wrote.
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); strings.Contains(out, planned) || strings.Contains(out, note) {
		t.Errorf("with no systemd and sshd behind, the setup plans a reload it cannot do (%d):\n%s", code, out)
	}
}

// BUG (review round 2, Mythos): the apply's check of the pieces after their run passes when it
// could not be made. readDoorSetup's read of the pieces as root, when it does not run (Docker
// gone between the pieces' run and the check: a daemon restarting, out of memory), leaves a
// refusal and no fact of any piece, and applyDoorSetup looks only at the facts of its second
// read, never at its refusals: no piece differs, so nothing "did not hold", the failure is
// said nowhere, and the setup ends on "this server is ready for project users", exit 0. The
// first read of the same run that does not run stops every step, said (readPieces).
func TestProjectUsersSetupSaysAPiecesCheckItCouldNotMake(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	// Docker stops answering the pieces' read once their drop-in is there: the reads after
	// the pieces' run, never those before it.
	write(t, filepath.Join(bin, "docker-real"), readString(filepath.Join(bin, "docker")), 0o755)
	replaceFake(t, filepath.Join(bin, "docker"), `#!/bin/sh
h=${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}
case "$*" in
  "run --rm --network "*"/:/host:ro"*"echo `+remote.DoorSSHDNone+`"*)
    [ ! -e "$h`+remote.DoorSSHDropIn+`" ] || { : >"$h/read-failed"; echo "Cannot connect to the Docker daemon" >&2; exit 125; } ;;
esac
exec "$(dirname "$0")/docker-real" "$@"
`)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the pieces' run went, and the read after it did not.
	if !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) || !fileExists(filepath.Join(host, "read-failed")) {
		t.Fatalf("the pieces were not put, or their read after it ran (%d):\n%s", code, out)
	}
	if code == 0 {
		t.Errorf("the pieces' check after their run could not be made, and the setup ends as done, saying nothing of it (%d):\n%s", code, out)
	}
}
