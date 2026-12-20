package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A read whose live log does not open (its owner or its mode changed, which --server-setup puts
// back) is refused with the bare words "the activity log could not be read": no code and no way
// out, for a reader who can only pass it on, so the project user has nothing to tell the admin
// and the admin nothing to look up. Every other file of the log that does not read says so for
// the admin, by W0018 (activity.Scan's CutUnread: the same log failing once it is open, a
// rotated file, the directory that does not list), and a server with no log says to ask the
// admin for --server-setup (noActivityLog). What failed is kept for the admin in the refusals'
// log, as before.
//
// Review round 2 (Mythos): fails until a read whose log does not open tells its reader to turn
// to the server's admin, by a code said for the admin (report.ActivityUnread fits it) or a fix
// as noActivityLog's.
func TestDoorReadRefusedForALogThatDoesNotOpenNamesTheAdmin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	writeActivity(t, log, shopLine(time.Now(), "1.own"))
	if err := os.Chmod(log, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(log); err == nil {
		f.Close()
		t.Skip("this user opens a file of mode 0 (root)")
	}
	code, out, said := readThroughDoor(t, dir, log, "1d")
	if code != 2 || out != "" {
		t.Errorf("a log that does not open: exit %d (want 2, a refusal), shown %q (want nothing)", code, out)
	}
	if !strings.Contains(said, "the server's admin") {
		t.Errorf("a log that does not open: the refusal names no admin to turn to, by a code or a fix:\n%s", said)
	}
	if kept := readString(filepath.Join(dir, "refused.log")); !strings.Contains(kept, log) {
		t.Errorf("the refusals' log does not hold what failed:\n%s", kept)
	}
}
