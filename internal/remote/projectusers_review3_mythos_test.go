package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// review3Host is a host root for the pieces' read and run: an sshd that listens (pid 4242, its
// pid file /run/sshd.pid written at pidAt), run by systemd's ssh.service, whose reload has sshd
// write its pid file again and is counted in the host's reloads file; sshd's own body is sshd.
func review3Host(t *testing.T, sshd string, pidAt time.Time) (host, bin string) {
	t.Helper()
	host = t.TempDir()
	bin = filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	for name, body := range map[string]string{
		"sshd": sshd,
		"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'MainPID=4242\nId=ssh.service\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "show -p ActiveState --value ssh.service") echo active ;;
  "reload ssh.service") echo reload >>"` + host + `/reloads"; touch -t 209901010000 "` + pid + `" ;;
esac`,
		"sleep": ":",
	} {
		write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, pid, "4242\n")
	for _, dir := range []string{"proc/4242", "run/systemd/system", filepath.Dir(DoorSSHDropIn)} {
		if err := os.MkdirAll(filepath.Join(host, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(pid, pidAt, pidAt); err != nil {
		t.Fatal(err)
	}
	return host, bin
}

// review3Read is what DoorPiecesRead finds of sshd on host, no piece asked.
func review3Read(t *testing.T, host, bin string) DoorHost {
	t.Helper()
	c := exec.Command("sh", "-c", DoorPiecesRead, "sh", host)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := c.Output()
	if err != nil {
		t.Fatalf("the read: %v\n%s", err, out)
	}
	h, err := DoorPiecesStale(nil, string(out))
	if err != nil {
		t.Fatalf("the read's lines: %v\n%q", err, out)
	}
	return h
}

// BUG (review round 3, Mythos): the read and the run ask one file's time whether the live sshd
// reads the door's drop-in (sshdPidFile's behind: the drop-in newer than sshd's pid file), and
// sshd reads the drop-in only as the rest of its config has it: through the Include in
// /etc/ssh/sshd_config, after whatever it reads before it. add judges those files (doorSSHDTakes,
// sshd -T) and its two fixes are edits of them: "include it in /etc/ssh/sshd_config, at its
// top" and "drop that setting from the Match or the file sshd reads before it". Once the admin
// made the edit, add passes, and from there nothing says that the sshd that listens has not
// read it: the drop-in is older than the pid file, so the read says "sshd read", --server-info
// and add warn of nothing, and the setup has nothing to change. Seen on Ubuntu 24.04 (OpenSSH
// 9.6, systemd 255), each time after the setup had reloaded sshd: with no Include, the setup
// said "reloaded sshd (ssh.service), which now reads /etc/ssh/sshd_config.d/devopsy.conf",
// which sshd did not; add refused, the Include was put back, add made the user, --server-info
// said nothing of sshd, and every project user's login ended on "Permission denied" until a
// reload by hand. With "PermitUserRC yes" for the group in a file read first, add refused, the
// file was removed, add made the user, --server-info said nothing, and a project user's
// ~/.ssh/rc still ran at its next login, which is what that check is there to keep out, until
// a reload by hand. Before the pieces moved to the setup the first add's reboot covered both:
// its marker stayed until the boot that read every file. What the live sshd has not read is
// its config as its files now have it, not the drop-in alone.
func TestDoorPiecesReadSaysAnSSHDThatHasNotReadItsConfig(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]struct{ file, text string }{
		// add's fix for a sshd_config that includes no sshd_config.d.
		"the Include added to sshd_config": {"etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin prohibit-password\n"},
		// add's fix for a setting an earlier file sets first for the project users' group.
		"a setting dropped from a file sshd reads first": {"etc/ssh/sshd_config.d/00-site.conf", "# Match Group devopsy-projects\n#\tPermitUserRC yes\n"},
	} {
		now := time.Now()
		// sshd reloaded an hour ago, after the drop-in and the rest of its config were written.
		host, bin := review3Host(t, `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, now.Add(-time.Hour))
		for file, text := range map[string]string{
			DoorSSHDropIn:                        doorDropIn("deploy"),
			"etc/ssh/sshd_config":                "PermitRootLogin prohibit-password\n",
			"etc/ssh/sshd_config.d/00-site.conf": "Match Group devopsy-projects\n\tPermitUserRC yes\n",
		} {
			write(t, filepath.Join(host, file), text)
			if err := os.Chtimes(filepath.Join(host, file), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		// sshd_config.d itself as old as its files: its time counts too (a file removed).
		if err := os.Chtimes(filepath.Join(host, "etc/ssh/sshd_config.d"), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		// The control: an sshd started after every file of its config has read them.
		if h := review3Read(t, host, bin); !h.SSHDListens || h.SSHDBehind {
			t.Fatalf("%s: the control, an sshd started after its config and the drop-in: %+v", name, h)
		}
		// The admin's edit, as add's fix says, and sshd not reloaded.
		write(t, filepath.Join(host, edit.file), edit.text)
		if h := review3Read(t, host, bin); !h.SSHDBehind {
			t.Errorf("%s since sshd started, and the read takes sshd for having read the door's drop-in: %+v", name, h)
		}
	}
}

// BUG (review round 3, Mythos): the pieces' run asks the files' times whether sshd has read a
// drop-in the run itself just wrote (sshdTake's behind, the drop-in newer than sshd's pid
// file). With a pid file dated ahead of the clock (a clock set back since sshd last started or
// reloaded: a time sync's step after a boot on a wrong clock, a date set by hand) the new
// drop-in is the older file, so the run writes it, reloads nothing and says nothing, and the
// setup, which said before asking that devopsy reloads sshd once its drop-in is in place, ends
// on "this server is ready for project users", exit 0, the live sshd without the drop-in until
// the clock passes the pid file's time. Seen on Ubuntu 24.04 with the pid file's time set an
// hour ahead (touch -d): "wrote /etc/ssh/sshd_config.d/devopsy.conf", no reload, ready. A
// drop-in this run wrote is one the sshd that was already listening has not read, whatever
// the times say.
func TestDoorPiecesScriptHasSSHDReadADropInItJustWrote(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	run := func(pidAt time.Time) (string, int, string) {
		t.Helper()
		host, bin := review3Host(t, `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, pidAt)
		c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		b, _ := os.ReadFile(filepath.Join(host, "reloads"))
		return string(out), strings.Count(string(b), "reload"), host
	}
	// The control: sshd started an hour ago, the drop-in written now, sshd reloaded.
	if out, reloads, _ := run(time.Now().Add(-time.Hour)); reloads != 1 || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") {
		t.Fatalf("the control, a new drop-in under an sshd started before it (%d reloads):\n%s", reloads, out)
	}
	// The same, sshd's pid file dated an hour ahead of the clock.
	out, reloads, host := run(time.Now().Add(time.Hour))
	if _, err := os.Stat(filepath.Join(host, DoorSSHDropIn)); err != nil || !strings.Contains(out, SetupPut+" "+DoorSSHDropIn+"\n") {
		t.Fatalf("the drop-in was not written: %v\n%s", err, out)
	}
	if reloads != 1 {
		t.Errorf("the run wrote sshd's drop-in and did not have the listening sshd read it, its pid file dated ahead of the clock (%d reloads):\n%s", reloads, out)
	}
}
