package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BUG (review round 1, Mythos): a drop-in sshd refuses is put back by writing its old text
// again (`printf >`), which gives the file a new modification time. The live sshd read exactly
// that text, yet its pid file is now older than the drop-in, so the read says it is behind
// (sshdPidFile's -newer): --server-info and add then warn that sshd "has not read the door's
// drop-in since devopsy changed it" and that project users log in by other settings, and the
// setup's facts say devopsy reloads sshd for it, all for a file sshd has as it is. Put back
// as it was is its text and its time (a copy kept and moved back).
func TestDoorPiecesScriptPutsADropInBackAsSSHDReadIt(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	host := t.TempDir()
	bin := filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	dropIn := filepath.Join(host, DoorSSHDropIn)
	// sshd refuses the config while the host's refuse file is there (an option of the new
	// drop-in this sshd does not know, a typo elsewhere in sshd_config).
	write(t, filepath.Join(bin, "sshd"), `#!/bin/sh
case $1 in
  -T) echo "pidfile /run/sshd.pid" ;;
  -t) [ ! -e "`+host+`/refuse" ] || { echo "sshd_config: Bad configuration option" >&2; exit 255; } ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An older devopsy's drop-in, and an sshd started after it: sshd read it.
	const older = "# an older devopsy's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	write(t, dropIn, older)
	write(t, pid, "4242\n")
	if err := os.MkdirAll(filepath.Join(host, "proc", "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	for f, age := range map[string]time.Duration{dropIn: 2 * time.Hour, filepath.Dir(dropIn): 2 * time.Hour, pid: time.Hour} {
		at := time.Now().Add(-age)
		if err := os.Chtimes(f, at, at); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		c := exec.Command("sh", "-c", DoorPiecesRead, "sh", host)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("the read: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// The control: sshd read the drop-in it started on.
	if got := read(); got != DoorSSHDRead {
		t.Fatalf("an sshd started after its drop-in reads as %q, want %q", got, DoorSSHDRead)
	}
	write(t, filepath.Join(host, "refuse"), "")
	c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := c.CombinedOutput()
	if code := c.ProcessState.ExitCode(); code != RootSaid || !strings.Contains(string(out), "put the drop-in back as it was") {
		t.Fatalf("a drop-in sshd refuses (%d):\n%s", code, out)
	}
	if b, _ := os.ReadFile(dropIn); string(b) != older {
		t.Fatalf("the drop-in put back:\n%s", b)
	}
	if got := read(); got != DoorSSHDRead {
		t.Errorf("a drop-in put back as it was, which sshd read, reads as %q, want %q", got, DoorSSHDRead)
	}
}

// refusingSSHD is a host root whose sshd refuses its config in both test modes, as a real sshd
// does (-T runs -t's checks before it prints anything: OpenSSH 10.0 by hand, a bad option in a
// drop-in, prints nothing and exits 255), beside a pid file older than devopsy's drop-in, and
// a systemd whose ssh.service runs that sshd and logs each reload in the host's reloads file.
func refusingSSHD(t *testing.T) (host, bin string) {
	t.Helper()
	host = t.TempDir()
	bin = filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	for name, body := range map[string]string{
		"sshd": `echo "/etc/ssh/sshd_config line 3: Bad configuration option: Bogus" >&2; exit 255`,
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
	// The sshd of the pid file runs.
	if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(pid)), "proc", "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(pid, old, old); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, DoorSSHDropIn), doorDropIn("deploy"))
	return host, bin
}

// The pieces' run reloads no sshd on a config sshd refuses, its drop-in in sync and not written
// by this run (so with no sshd -t of the run's own): the pid file's path comes from sshd -T,
// which prints nothing for a config it refuses, so no pid file is known and nothing is
// reloaded. That read is the one check before such a reload: a pid file found another way
// would reload sshd on a config never checked, and sshd reloaded on one it refuses exits.
func TestDoorPiecesScriptReloadsNoSSHDOnAConfigItRefuses(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	host, bin := refusingSSHD(t)
	c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := c.CombinedOutput()
	if b, _ := os.ReadFile(filepath.Join(host, "reloads")); len(b) > 0 {
		t.Errorf("sshd reloaded on a config it refuses (exit %d):\n%s", c.ProcessState.ExitCode(), out)
	}
}

// BUG (review round 1, Mythos): a config sshd refuses reads as no sshd listening. sshdPidFile
// drops what sshd -T says on stderr and takes its failure for "it names no pid file", so the
// read's last line is DoorSSHDNone: with the drop-in in sync, the setup's facts have nothing
// to change and it ends on "ready for project users", exit 0, and --server-info says nothing,
// while the sshd that listens has not read the drop-in and its config does not parse (by hand
// on OpenSSH 10.0: a bad option in another drop-in, the door's touched, the pieces' run says
// nothing and exits 0). What devopsy cannot tell is no sshd that does not listen.
func TestDoorPiecesReadTellsAConfigSSHDRefusesFromNoSSHD(t *testing.T) {
	t.Parallel()
	host, bin := refusingSSHD(t)
	c := exec.Command("sh", "-c", DoorPiecesRead, "sh", host)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("the read: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got == DoorSSHDNone {
		t.Errorf("an sshd that refuses its config, its pid file older than the drop-in, reads as %q: no sshd listening", got)
	}
}
