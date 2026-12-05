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
	from := strings.Index(s, "old=$(cat ")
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
	for f, age := range map[string]time.Duration{dropIn: 2 * time.Hour, pid: time.Hour} {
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
	if code := c.ProcessState.ExitCode(); code != RootSaid || !strings.Contains(string(out), "put back as it was") {
		t.Fatalf("a drop-in sshd refuses (%d):\n%s", code, out)
	}
	if b, _ := os.ReadFile(dropIn); string(b) != older {
		t.Fatalf("the drop-in put back:\n%s", b)
	}
	if got := read(); got != DoorSSHDRead {
		t.Errorf("a drop-in put back as it was, which sshd read, reads as %q, want %q", got, DoorSSHDRead)
	}
}
