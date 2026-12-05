package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BUG (review round 2, Mythos): sshdPidFile tells an sshd that refuses its config by what
// sshd -T said, never by its exit: an sshd -T that fails saying nothing (one that crashes or
// is killed, whose only word is the shell's own, outside the capture) leaves $refused empty,
// and the read's last line is DoorSSHDNone, as before round 1's fix for a config sshd refuses:
// no sshd listening, nothing to reload, the setup ready, while the sshd that listens has not
// read the drop-in. That it failed is its exit; what it said is only the detail.
func TestDoorPiecesReadTellsAnSSHDFailingSilentlyFromNoSSHD(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	bin := filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	reviewFakes(t, bin, map[string]string{"sshd": `exit 255`})
	// An sshd that listens, started before the drop-in.
	write(t, pid, "4242\n")
	if err := os.MkdirAll(filepath.Join(host, "proc", "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(pid, old, old); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, DoorSSHDropIn), doorDropIn("deploy"))
	c := exec.Command("sh", "-c", DoorPiecesRead, "sh", host)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("the read: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got == DoorSSHDNone {
		t.Errorf("an sshd -T that fails saying nothing reads as %q: no sshd listening", got)
	}
}
