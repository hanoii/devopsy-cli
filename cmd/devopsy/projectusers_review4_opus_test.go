package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// BUG (review round 4, Opus): round 3 stopped the pieces' run from judging sshd by the clock
// (a drop-in it wrote is reloaded whatever the times say, the reload confirmed by the pid file
// written after a marker of the run's), for a clock stepped back since sshd started. The apply's
// check after the run still judges by the clock: it reads the host again and takes sshd for
// behind while any file of its config is newer than its pid file, which, since round 3, is every
// file of sshd_config.d. After a boot on a clock ahead (a file there written then, cloud-init's,
// and sshd started after it), the run writes the drop-in, reloads sshd and confirms it, says
// "reloaded sshd", and the setup then fails on "what was applied did not hold: sshd has not read
// its config since it last changed", exit 1, "this server is not ready for project users". Each
// setup run again reloads sshd (Changes counts SSHDBehind) and fails the same, until the clock
// passes that file's time, and --server-info warns of an sshd behind meanwhile.
func TestProjectUsersSetupHoldsAReloadUnderAConfigFileDatedAhead(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	listeningSSHD(t, host, bin)
	// systemd's reload has sshd write its pid file by the clock, as sshd does, not in 2099: a few
	// minutes on, past the run's marker beyond any file system's granularity.
	now := time.Now()
	systemctl := readString(filepath.Join(bin, "systemctl"))
	if !strings.Contains(systemctl, "touch -t 209901010000 ") {
		t.Fatalf("listeningSSHD's systemctl:\n%s", systemctl)
	}
	write(t, filepath.Join(bin, "systemctl"), strings.Replace(systemctl, "touch -t 209901010000 ", "touch -t "+now.Add(5*time.Minute).Format("200601021504.05")+" ", 1), 0o755)
	// A boot on a clock an hour ahead, stepped back since: a file of sshd's config written then,
	// sshd started after it.
	ahead := now.Add(time.Hour)
	conf := filepath.Join(host, "etc", "ssh", "sshd_config.d", "50-cloud-init.conf")
	write(t, conf, "PasswordAuthentication no\n", 0o644)
	for file, at := range map[string]time.Time{conf: ahead.Add(-time.Minute), filepath.Join(host, "run", "sshd.pid"): ahead} {
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the drop-in written, sshd reloaded once and the reload confirmed.
	if sshdReloads(host) != 1 || !strings.Contains(out, "devopsy: reloaded sshd (ssh.service)") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("the control, a first setup reloading sshd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if code != 0 || strings.Contains(out, "what was applied did not hold") {
		t.Errorf("the setup reloaded sshd and confirmed it, then fails on a file of sshd's config dated ahead of the clock (%d):\n%s", code, out)
	}
	// Again: the file still ahead reads as sshd behind, so the setup reloads sshd again, and
	// holds what it confirmed.
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || strings.Contains(out, "what was applied did not hold") {
		t.Errorf("a second setup under a file of sshd's config dated ahead (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
}

// BUG (review round 4, Opus): round 3 made a config sshd refuses stop every setup step, since add
// refuses such a server and a setup applied in part over it is a state nobody chose, unless the
// drop-in there has another text than devopsy's (dropInEdited), which may be what sshd refuses
// and which the run then replaces. That takes the drop-in's text for what sshd refused, when sshd
// names the file it refuses in the very line the facts hold ("<file>: line N: ..."). With the
// drop-in edited (a line of the admin's) and sshd refusing a file of the admin's, no step is
// stopped: the main run applies (here /proc's unit, edited, written again), then the pieces' run
// writes the drop-in, sshd -t refuses, the old one is put back and the setup fails, the server
// applied in part, which add still refuses. docs/project-users.md says the setup "refuses every
// step before changing anything, with what sshd said, while sshd refuses another file".
func TestProjectUsersSetupChangesNothingWhileSSHDRefusesAnotherFile(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("a first setup (%d):\n%s", code, out)
	}
	// The admin's line in devopsy's drop-in, and a file of the admin's sshd refuses, whatever the
	// drop-in says.
	drop := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, drop, readString(drop)+"# allowed by the admin\n", 0o644)
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
echo "/etc/ssh/sshd_config.d/zz-site.conf: line 1: Bad configuration option: Bogus" >&2
exit 255
`, 0o755)
	// Another step with a change to make: /proc's unit edited.
	unit := filepath.Join(host, setup.ProcUnit)
	edited := readString(unit) + "# edited\n"
	write(t, unit, edited, 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	// The control: the setup fails, sshd refusing its config either way.
	if code == 0 || !strings.Contains(out, remote.SSHDRefusesMsg("/etc/ssh/sshd_config.d/zz-site.conf: line 1")) {
		t.Fatalf("the control, a setup with sshd refusing another file (%d):\n%s", code, out)
	}
	if readString(unit) != edited {
		t.Errorf("the setup changed the server though sshd refuses another file than devopsy's drop-in, then failed on it (%d):\n%s", code, out)
	}
}
