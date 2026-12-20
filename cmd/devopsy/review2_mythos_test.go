package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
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

// A count the read looked at as owed, whose line the deploy user's flush then writes as it was,
// where the scan is still to read, is shown once, as that line: the line pays the count looked
// at (activity.Pays), which then leaves the answer (activity.Unpaid). This is the path the
// read's one look relies on, and the one a fix of a count grown or of a mark written mid-scan
// must keep: a read stopped past the live log reads no paying line, and shows the count as it
// found it owed (TestDoorReadLooksAtItsCountsOnce).
func TestDoorReadShowsACountWrittenAsItWasByItsLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	turns := filepath.Join(dir, "turns")
	state := filepath.Join(turns, testProjectID, "state")
	write(t, log, "", 0o600)
	// Its first claim written, its second counted in the project's state.
	askThroughDoor(t, dir, log, vetsRead)
	askThroughDoor(t, dir, log, vetsRead)
	// The count moved to an hour two hours ago, as one the hour's turn left owed.
	past := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	var st map[string]any
	if err := json.Unmarshal([]byte(readString(state)), &st); err != nil {
		t.Fatal(err)
	}
	st["hour"] = past.Format(activity.HourFormat)
	counts, _ := st["counts"].(map[string]any)
	if len(counts) != 1 {
		t.Fatalf("the state counts %d keys, want 1: %s", len(counts), readString(state))
	}
	for _, c := range counts {
		c.(map[string]any)["hour"] = past.Format(activity.HourFormat)
		c.(map[string]any)["last"] = activity.Time(past.Add(time.Minute))
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	write(t, state, string(b), 0o600)
	fillLiveLog(t, log, 150000)
	g := activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}
	code, out, said := readStoppedInTheLiveLog(t, dir, log, func() {
		// Past the read's look: the count's line appended where the scan is still to read, then
		// the count taken off the state.
		g.FlushDoorTurns(turns, shopOwners, nil, testProjectID, time.Time{})
		written := 0
		for _, l := range activityLinesAt(t, log) {
			if l.Count > 0 {
				written++
			}
		}
		if written != 1 || len(activity.DoorPendingOf(turns, testProjectID, shopOwners, nil, time.Time{})) != 0 {
			t.Fatalf("the flush: %d count lines written, state:\n%s", written, readString(state))
		}
	})
	got := countsShown(out)
	if code != 0 || len(got) != 1 || got[0].Pending != "" || got[0].Line.Count != 1 || said != "" {
		t.Errorf("a count written as it was mid-scan: exit %d, counts %+v (want its line alone, of 1), said %q, shown:\n%s", code, got, said, out)
	}
}
