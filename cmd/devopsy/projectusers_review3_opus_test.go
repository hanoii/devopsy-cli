package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review round 3, Opus): round 2 took the setup's refusal of a config sshd refuses out of
// readPieces, so that devopsy's own drop-in edited into a line sshd refuses is written again,
// and with it went round 1's fix for such a config read as nothing to do. With devopsy's drop-in
// in sync and sshd refusing a file of the admin's, DoorFacts holds SSHDRefuses as neither a change
// (Changes) nor a refusal (Refused), and doorItemLines says nothing for a step with no change:
// the setup shows "the door's sudo rules, sshd's drop-in, keys command and links are as this
// devopsy writes them", not a word of sshd's refusal, and ends on "nothing to change: ... is
// ready for project users", exit 0, though docs/project-users.md says it fails while sshd
// refuses another file, and --project-users add refuses that very server (addProjectUser's
// SSHDRefuses check). Only while another piece differs does the pieces' run go, reach sshdTake's
// refused branch ("so devopsy did not have it read", of a drop-in it did not change) and fail:
// one server, two verdicts, by whatever else happens to differ.
func TestProjectUsersSetupCallsNoServerReadyWhoseSSHDRefusesItsConfig(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("a first setup (%d):\n%s", code, out)
	}
	// sshd refuses its config for a file of the admin's; devopsy's drop-in is as it writes it.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
echo "/etc/ssh/sshd_config.d/zz-bogus.conf: line 1: Bad configuration option: Bogus" >&2
exit 255
`, 0o755)
	// With another piece to write (the sudo rules gone) or none, the same verdict: the door on
	// the host refused, said, nothing written.
	if err := os.Remove(filepath.Join(host, remote.DoorSudoers)); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code == 0 || fileExists(filepath.Join(host, remote.DoorSudoers)) || !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Errorf("a setup with a piece to write and sshd refusing its config (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\nexit 0\n", 0o755)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes"); code != 0 || !fileExists(filepath.Join(host, remote.DoorSudoers)) {
		t.Fatalf("the sudo rules written again, sshd taking its config (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz-bogus.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n", 0o755)
	// The same server, its pieces now all in sync, sshd refusing as before.
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code == 0 || strings.Contains(out, "ready for project users") || !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Errorf("a setup whose sshd refuses its config, the drop-in in sync, calls the server ready (%d):\n%s", code, out)
	}
}

// BUG (review round 3, Opus): round 2 made the setup leave sshd's reload to the admin on a host
// whose init is not systemd (DoorFacts.Reloads, sshdTake's warning), and did not follow that to
// the other sites that offer the setup for it: --server-info (and add) warn of an sshd behind
// the drop-in with sshdReloadFix, "have devopsy reload sshd, which keeps open sessions:" and the
// setup's command, whatever the host's init. On such a host that command reloads nothing, and
// with its pieces in sync it does not even say sshd is behind: Changes counts SSHDBehind only
// where the run reloads, and doorItemLines says nothing for a step with no change, so it shows
// "the door's sudo rules, sshd's drop-in, keys command and links are as this devopsy writes
// them" (round 2's "reload it, as root" line shows only beside a piece to write). The fix
// offered leaves the warning it fixes, run after run.
func TestServerInfoOffersNoReloadTheSetupCannotDo(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	old := listeningSSHD(t, host, bin)
	// No systemd: no /run/systemd/system, and a systemctl that reaches none.
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho 'System has not been booted with systemd as init system (PID 1).' >&2\nexit 1\n", 0o755)
	if out, _ := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("a first setup with no systemd put no drop-in:\n%s", out)
	}
	// The rest set up by hand, as the project-users topic says for such a host: the space named
	// in the deploy user's config, which the setup refuses to add there.
	if err := os.MkdirAll(space, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, configFile(s), readString(configFile(s))+"\ndoor:\n  space: "+space+"\n", 0o644)
	old()
	info, _ := s.run(nil, "@devopsy@one:", "--server-info")
	// The control: --server-info sees the sshd behind the drop-in.
	i := strings.Index(info, "sshd has not read the door's drop-in since it last changed")
	if i < 0 {
		t.Fatalf("the control, --server-info with sshd behind the drop-in:\n%s", info)
	}
	// That warning's own entry, up to the blank line after it.
	entry, _, _ := strings.Cut(info[i:], "\n\n")
	if !strings.Contains(entry, "$ devopsy @devopsy@one: --project-users setup") {
		return
	}
	// The fix offered, run as offered.
	fixed, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if sshdReloads(host) == 0 {
		t.Errorf("--server-info offers the setup to reload an sshd behind the drop-in, which on a host with no systemd reloads nothing:\n%s\nthe setup (%d):\n%s", entry, code, fixed)
	}
}

// BUG (review round 3, Opus): the setup's note before it asks promises a reload of sshd for any
// drop-in not in sync (doorSetupNotes: "devopsy reloads sshd through systemd once its drop-in is
// in place", and that sshd then reads every other change to its config it has not read), but a
// drop-in with devopsy's text in another mode (a hardening script's 600 on sshd_config.d, which
// the read tells as "mode" and DoorPiecesStale folds into stale) has put set its mode back with
// no new modification time, so sshdTake rightly reloads nothing. The note says what devopsy does
// not do, before the question it is there to inform (and the apply then sets the mode back
// saying nothing of it: put's same text returns 1, so piece says no line).
func TestProjectUsersSetupPromisesNoReloadForAModeAlone(t *testing.T) {
	t.Parallel()
	const note = "devopsy reloads sshd through systemd once its drop-in is in place"
	s, host, space := doorSetupServer(t)
	listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
	// The control: a first setup writes the drop-in and reloads sshd, as its note says.
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 || !strings.Contains(out, note) || sshdReloads(host) != 1 {
		t.Fatalf("the control, a first setup (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	// The drop-in's mode alone changed.
	if err := os.Chmod(filepath.Join(host, remote.DoorSSHDropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if strings.Contains(out, note) && sshdReloads(host) == 1 {
		t.Errorf("the setup promises a reload of sshd for a drop-in whose mode alone changed, and reloads nothing (%d):\n%s", code, out)
	}
}
