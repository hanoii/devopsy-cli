package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BUG (review round 4, Opus): round 3 made sshd's whole config judge whether sshd read it
// (sshdPidFile's behind: sshd_config, sshd_config.d and the directory's own time), and kept the
// directory's time where the pieces' run puts the old drop-in back after sshd refused the new one
// (touch -r "$dref"), so that a put-back reads as nothing new. Its other branch, a drop-in with
// no old one to put back (a first setup, devopsy's own text the one sshd refuses), removes the
// new file and leaves the directory's time as the write and the removal made it: newer than
// sshd's pid file, so the read takes an sshd whose config is as it was for one that has not read
// it. --server-info and add then warn that sshd has not read its config, offering the setup to
// reload it, and the setup's plan promises a reload for a config nobody changed.
func TestDoorPiecesScriptRemovingItsDropInLeavesNoSSHDBehind(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	// run is the pieces' drop-in lines on a host whose sshd started an hour ago, after its config
	// (sshd_config.d an hour older), and refuses any config with devopsy's drop-in; old the drop-in
	// there before, "" for none. It returns what the read finds of sshd afterwards.
	run := func(old string) (DoorHost, string) {
		t.Helper()
		now := time.Now()
		host, bin := review3Host(t, "", now.Add(-time.Hour))
		drop := filepath.Join(host, DoorSSHDropIn)
		write(t, filepath.Join(bin, "sshd"), `#!/bin/sh
case $1 in
  -T) echo "pidfile /run/sshd.pid" ;;
  -t) if grep -q AuthorizedKeysCommandUser `+Quote(drop)+` 2>/dev/null; then
      echo "`+DoorSSHDropIn+`: line 6: Bad configuration option: DisableForwarding" >&2; exit 255
    fi ;;
esac
`)
		if old != "" {
			write(t, drop, old)
			if err := os.Chtimes(drop, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(filepath.Dir(drop), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if h := review3Read(t, host, bin); !h.SSHDListens || h.SSHDBehind {
			t.Fatalf("an sshd started after its config, before the run: %+v", h)
		}
		c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		if _, err := os.Stat(drop); (old == "") != os.IsNotExist(err) {
			t.Fatalf("the drop-in after sshd refused the new one (%v):\n%s", err, out)
		}
		return review3Read(t, host, bin), string(out)
	}
	// The control: an old drop-in put back, its directory's time with it, reads as read.
	if h, out := run("# the admin's own\n"); h.SSHDBehind {
		t.Fatalf("the control, an old drop-in put back: %+v\n%s", h, out)
	}
	// No drop-in before: the new one removed.
	if h, out := run(""); h.SSHDBehind {
		t.Errorf("the run removed the drop-in sshd refused, its config now as sshd read it, and the read takes sshd for behind it: %+v\n%s", h, out)
	}
}
