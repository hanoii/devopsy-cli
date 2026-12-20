package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review 1, the Mythos reviewer's tests of a project user's read of the activity log
// (--door activity-read). Each test that fails names the bug it proves.

// mythosOwn is a line of the door's test project's own at at, op its id.
func mythosOwn(at time.Time, op string) activity.Line {
	return activity.Line{T: activity.Time(at), As: "devopsy-shop", Project: testProjectID, Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "exec",
		Service: strings.Repeat("s", 40), Op: op, Pid: 7}
}

// A read whose own lock cannot be taken for what the door keeps (its directory of the projects'
// turns no directory, as a disk with no room or no inode left fails the lock's first making)
// is refused with no path of the deploy user's said to the project user, the whole error in the
// refusals' log alone, as every failure on what the door keeps for its users is said
// (doorSide.startFailed, internals/door.md).
//
// BUG (review 1, Mythos): takeReadLock's own failure goes through doorSide.refused, which says
// the error whole: the project user reads the deploy user's path of the door's directory
// ("mkdir <the door's directory>/activity: ...", or the lock's own "open
// <the door's directory>/activity/<id>.read: no space left on device").
func TestReview1MythosAReadLockThatFailsNamesNoPathOfTheDeployUsers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	writeActivity(t, log, mythosOwn(time.Now(), "1.own"))
	// Where the read's lock is made, beside the project's turns: a file, so the lock is not made.
	write(t, filepath.Join(dir, "turns"), "", 0o600)
	code, out, said := readThroughDoor(t, dir, log, "1d")
	if code == 0 || out != "" || said == "" {
		t.Fatalf("a read with no lock: exit %d, shown %q, said %q", code, out, said)
	}
	if strings.Contains(said, dir) {
		t.Errorf("the door said a path of the deploy user's to the project user:\n%s", said)
	}
	if kept := readString(filepath.Join(dir, "refused.log")); !strings.Contains(kept, filepath.Join(dir, "turns")) {
		t.Errorf("the refusals' log does not hold the whole error:\n%s", kept)
	}
}
