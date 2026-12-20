package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/testfile"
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

// A read cut by a rotated file it could not read (one damaged or still being compressed, one
// the deploy user may not read) says another thing than a read cut by its budget: nothing
// brings back what the budget left out, and a file that does not read is the admin's to fix.
//
// BUG (review 1, Mythos): activityRead says one line for every cut (read.Short), with the
// budget and the deadline as its reason ("a read shows the newest 1 MiB at most, and stops
// after 30 seconds"), also where neither was reached and a file within the age did not read:
// the project user is told of a limit when its read lost lines to a fault only the admin can
// fix, and the fault is told to nobody until the admin reads the log itself.
func TestReview1MythosAReadCutByAFileItCouldNotReadSaysSo(t *testing.T) {
	t.Parallel()
	now := time.Now()
	// Past its budget: more of the project's own lines than a read shows.
	full := t.TempDir()
	var ls []activity.Line
	for i := range activityReadMax/100 + 1000 {
		ls = append(ls, mythosOwn(now, fmt.Sprintf("1764597611.%06d", i)))
	}
	writeActivity(t, filepath.Join(full, "activity.log"), ls...)
	code, out, budget := readThroughDoor(t, full, filepath.Join(full, "activity.log"), "1d")
	if code != 0 || out == "" || budget == "" {
		t.Fatalf("past the budget: exit %d, %d bytes shown, said %q", code, len(out), budget)
	}
	// Well within both bounds, its one rotated file within the age no gzip stream.
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	writeActivity(t, log, mythosOwn(now, "2.live"))
	if err := testfile.Write(log+".1.gz", []byte("no gzip stream\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	code, out, unread := readThroughDoor(t, dir, log, "1d")
	if code != 0 || len(activityEntries(out)) != 1 || unread == "" {
		t.Fatalf("a rotated file that does not read: exit %d, shown %q, said %q", code, out, unread)
	}
	if unread == budget {
		t.Errorf("a read cut by a file it could not read says what a read past its budget says:\n%s", unread)
	}
}

// A destroy whose last step fails once the project's id went (its entry's removal refused, the
// second of that step's removals) is finished by the same command run again, and nothing of
// the user's is left then, its reads' lock included.
//
// BUG (review 1, Mythos): doorUsers.drop removes the id first and names the reads' lock by the
// id it reads, so the run again, which finds no id, no longer knows the lock's name and leaves
// <id>.read for good: the flush of the door's turns leaves that file too, and nothing else
// removes it. The same file is left by a read past its start that takes its lock (made anew,
// pathlock.Take) once drop removed it.
//
// Not parallel: it sets DEVOPSY_HOME and PATH (newRemovalCut, t.Setenv), which the destroy's
// in-process run reads.
func TestReview1MythosADestroyFailedPastItsIdLeavesNoReadLock(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// The entries' directory takes no change: the entry's removal fails, in the last step.
	users := filepath.Dir(c.entry)
	if err := os.Chmod(users, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(users, 0o755) })
	code := c.destroy(s, 0)
	if err := os.Chmod(users, 0o755); err != nil {
		t.Fatal(err)
	}
	if code == 0 {
		t.Log("root removes a file from a directory of any mode: the case is not checked")
		return
	}
	if ends := c.ends(activity.KindProjectUserDestroy); len(ends) != 1 || ends[0].Step != userDestroyStepIDs[len(userDestroyStepIDs)-1] {
		t.Fatalf("the destroy did not fail in its last step: %+v", ends)
	}
	if code := c.destroy(s, 0); code != 0 {
		t.Errorf("run again: exit %d", code)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// A read refused leaves its record (its line in the refusals' log, its door-refused line)
// whatever its caller does with the door's stderr: a caller that closed its reading end, or
// leaves it full and unread, reads no refusal, and the admin still does.
//
// BUG (review 1, Mythos): doorRefusedSaying says a refusal before it records it, and the door
// leaves SIGPIPE at its default: a door whose caller closed its stderr's reading end dies at
// the saying, and one whose caller leaves the pipe full and unread stops there until the
// read's timer ends it, the refusal recorded by neither. The read's one written line is its
// refusal's, and the same order serves every request's refusal.
func TestReview1MythosAReadRefusedIsRecordedWhateverItsStderr(t *testing.T) {
	t.Parallel()
	for name, fill := range map[string]bool{"its reading end closed": false, "full and unread": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
			writeActivity(t, log, mythosOwn(time.Now(), "1.own"))
			// Another read under way: this one is refused for now.
			if err := os.MkdirAll(filepath.Join(dir, "turns"), 0o700); err != nil {
				t.Fatal(err)
			}
			lock, err := pathlock.Take(doorReadLockOf(filepath.Join(dir, "turns", testProjectID)), "", syscall.LOCK_EX, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			// The door's stderr, a pipe its caller never reads: closed at its reading end, or full.
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if fill {
				// One look at the descriptor: each Fd sets it to block again.
				fd := int(w.Fd())
				if err := syscall.SetNonblock(fd, true); err != nil {
					t.Fatal(err)
				}
				for buf := make([]byte, 4096); ; {
					if _, err := syscall.Write(fd, buf); err != nil {
						break
					}
				}
				if err := syscall.SetNonblock(fd, false); err != nil {
					t.Fatal(err)
				}
			} else {
				r.Close()
			}
			c := exec.Command(os.Args[0], "-test.run", "^$")
			c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+kept, "DEVOPSY_TEST_DOOR_ASKED="+doorActivityReadRequest,
				"DEVOPSY_TEST_DOOR_READ=1d", "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_READ_STOP=2s")
			c.Stderr = w
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				_ = c.Wait()
				close(done)
			}()
			// Recorded, or the door ended: whichever comes first.
			recorded := func() bool {
				return readString(kept) != "" && strings.Contains(readString(log), `"kind":"`+activity.KindDoorRefused+`"`)
			}
			ended := false
			for until := time.Now().Add(startWait); !recorded() && !ended && time.Now().Before(until); {
				select {
				case <-done:
					ended = true
				case <-time.After(10 * time.Millisecond):
				}
			}
			if !ended {
				_ = c.Process.Kill()
				<-done
			}
			if !recorded() {
				t.Errorf("a read refused left no record (the door: %s): the refusals' log %q, the activity log:\n%s", c.ProcessState, readString(kept), readString(log))
			}
		})
	}
}
