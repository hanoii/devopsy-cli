package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// reviewAskRead is a project user's claim of a read of its variables, which the door writes the
// first time in an hour and counts after (TestDoorReadShowsItsProjectsLinesAlone).
const reviewAskRead = `{"kind":"read","phase":"note","env":"shop/prod","what":"vars"}`

// reviewAsk asks the door for the line ask on the log at log, as a project user's devopsy does
// (--door activity), in a helper process (doorComposeHelper).
func reviewAsk(t *testing.T, dir, log, ask string) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest, "DEVOPSY_TEST_DOOR_ASK="+ask, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("an ask: %v\n%s", err, out)
	}
}

// reviewHeldPos is how far the process pid has read its file at path (its fdinfo's pos), false
// where it holds it open no more.
func reviewHeldPos(pid int, path string) (int64, bool) {
	proc := "/proc/" + strconv.Itoa(pid)
	fds, err := os.ReadDir(proc + "/fd")
	if err != nil {
		return 0, false
	}
	for _, fd := range fds {
		if l, err := os.Readlink(proc + "/fd/" + fd.Name()); err != nil || l != path {
			continue
		}
		info, err := os.ReadFile(proc + "/fdinfo/" + fd.Name())
		if err != nil {
			return 0, false
		}
		for _, line := range strings.Split(string(info), "\n") {
			if v, ok := strings.CutPrefix(line, "pos:"); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// reviewState is the process pid's state (/proc's: T stopped, Z ended), 0 where it reads none.
func reviewState(pid int) byte {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if i := bytes.LastIndexByte(b, ')'); err == nil && i > 0 && len(b) > i+2 {
		return b[i+2]
	}
	return 0
}

// reviewOtherTenants writes the log's rotated file .1, of now, with n lines of another project's
// alone: a read keeps none of them, and scanning them takes it a while.
func reviewOtherTenants(t *testing.T, log string, n int) {
	t.Helper()
	b, err := activity.Encode(activity.Line{T: activity.Time(time.Now()), As: "devopsy-blog", Project: "00000000000000bb", Kind: activity.KindCompose,
		Phase: activity.PhaseExec, Env: "blog/prod", Verb: "up", Op: "1764597611.0000bb", Service: strings.Repeat("s", 100)}, time.Now(), activity.MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log+".1", bytes.Repeat(b, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// reviewReadStoppedMidScan runs the door's read of the log at log since a day in a helper
// process, stops it once its scan has read the live log whole and is in the rotated .1
// (reviewOtherTenants: the read's first look at its counts behind it, its second ahead), runs mid
// while it is stopped, lets it go on, and is its exit, stdout and stderr.
func reviewReadStoppedMidScan(t *testing.T, dir, log string, mid func()) (int, string, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("it reads where a process is in a file from /proc")
	}
	live, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := os.Stat(log + ".1")
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_ASKED="+doorActivityReadRequest, "DEVOPSY_TEST_DOOR_READ=1d", "DEVOPSY_TEST_DOOR_ACTIVITY="+log,
		// Bounds far past the scan's, so a loaded machine cuts nothing.
		"DEVOPSY_TEST_DOOR_READ_WAIT=2m", "DEVOPSY_TEST_DOOR_READ_STOP=3m")
	var out, errs bytes.Buffer
	c.Stdout, c.Stderr = &out, &errs
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pid := c.Process.Pid
	done := false
	t.Cleanup(func() {
		if !done {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	caught := false
	for deadline := time.Now().Add(startWait); !caught; {
		if time.Now().After(deadline) {
			t.Fatal("the read never got past the live log into .1")
		}
		livePos, liveHeld := reviewHeldPos(pid, log)
		rotPos, rotHeld := reviewHeldPos(pid, log+".1")
		if !liveHeld || livePos < live.Size() || !rotHeld {
			if reviewState(pid) == 'Z' {
				t.Fatal("the read ended before it was caught")
			}
			time.Sleep(time.Millisecond)
			continue
		}
		if rotPos >= rotated.Size() {
			t.Fatal("the read was caught past .1: make .1 longer")
		}
		if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		for reviewState(pid) != 'T' {
			if time.Now().After(deadline) {
				t.Fatal("the read never stopped")
			}
			time.Sleep(time.Millisecond)
		}
		// Stopped: where it is now is where it stays until it goes on.
		livePos, liveHeld = reviewHeldPos(pid, log)
		rotPos, rotHeld = reviewHeldPos(pid, log+".1")
		if !liveHeld || livePos < live.Size() || !rotHeld || rotPos >= rotated.Size() {
			t.Fatalf("the read stopped elsewhere: the live log at %d of %d (%v), .1 at %d of %d (%v)", livePos, live.Size(), liveHeld, rotPos, rotated.Size(), rotHeld)
		}
		caught = true
	}
	mid()
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	done = true
	return c.ProcessState.ExitCode(), out.String(), errs.String()
}

// reviewCounts are the lines of out, a read's answer, that carry a count: a count not yet
// written, or the line a count was written as.
func reviewCounts(out string) []activity.Entry {
	var es []activity.Entry
	for _, raw := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if e := activity.Parse(raw); e.Parsed && e.Line.Count > 0 {
			es = append(es, e)
		}
	}
	return es
}

// reviewOwners name the test's project user's turns' directory, as the deploy user's flush reads
// them.
func reviewOwners(name string) (activity.DoorOwner, bool) {
	return activity.DoorOwner{Who: activity.DoorWho{As: "devopsy-shop", Project: testProjectID}, Caps: activity.DoorCapsOf(0), Level: "shop/"}, name == testProjectID
}

// BUG (review 1, Opus): a count the deploy user's flush writes while the door's read scans the
// rotated files is shown nowhere, the read saying nothing of it. activityRead reads the
// project's counts again after its scan (DoorPendingOf, its second call), which replaces the
// first: the scan read the live log before the flush appended the count's line, and the second
// look finds the count no longer owed. A sweep at any operation's start of the deploy user's,
// or any door turn of the project's, flushes; a scan of the rotated files (--since 7d on a busy
// server) takes seconds to its 30. The read should show the count it found owed at its start
// (its first look, less what the scan found written), once.
func TestReview1OpusACountFlushedMidScanIsShown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	turns := filepath.Join(dir, "turns")
	state := filepath.Join(turns, testProjectID, "state")
	write(t, log, "", 0o600)
	// Its first claim written, its second counted in the project's state.
	reviewAsk(t, dir, log, reviewAskRead)
	reviewAsk(t, dir, log, reviewAskRead)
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
	// The control: a read with nothing between its two looks shows the count once.
	if code, out, _ := readThroughDoor(t, dir, log, "1d"); code != 0 || len(reviewCounts(out)) != 1 || reviewCounts(out)[0].Pending == "" {
		t.Fatalf("the control: exit %d, counts %+v, shown:\n%s", code, reviewCounts(out), out)
	}
	reviewOtherTenants(t, log, 150000)
	g := activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}
	code, out, said := reviewReadStoppedMidScan(t, dir, log, func() {
		// The deploy user's flush, as a sweep runs it: the count's line appended, then the count
		// taken off the state.
		g.FlushDoorTurns(turns, reviewOwners, nil, testProjectID, time.Time{})
		written := 0
		for _, l := range activityLinesAt(t, log) {
			if l.Count > 0 {
				written++
			}
		}
		if written != 1 || len(activity.DoorPendingOf(turns, testProjectID, reviewOwners, nil, time.Time{})) != 0 {
			t.Fatalf("the flush: %d count lines written, state:\n%s", written, readString(state))
		}
	})
	if got := reviewCounts(out); code != 0 || len(got) != 1 {
		t.Errorf("a count flushed mid-scan: exit %d, %d counts shown (want 1), said %q, shown:\n%s", code, len(got), said, out)
	}
}

// BUG (review 1, Opus): a read whole within its budget says older lines were left out, and
// drops a count, when the project's counts grew while it scanned. activityRead caps its second
// look at the counts (DoorPendingOf after the scan) at the bytes of its first, not at the room
// the answer has left: a project with no count at the read's start caps them at 0, so a
// count its own request makes meanwhile (a compose exec past its cap, a claim) is "cut", and
// the door says "older lines of the activity log left out" of a read that left out nothing.
func TestReview1OpusAReadWholeSaysNothingLeftOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	turns := filepath.Join(dir, "turns")
	write(t, log, "", 0o600)
	// Its first claim written: nothing counted at the read's start.
	reviewAsk(t, dir, log, reviewAskRead)
	reviewOtherTenants(t, log, 150000)
	code, out, said := reviewReadStoppedMidScan(t, dir, log, func() {
		// The same claim again, counted, while the read scans.
		reviewAsk(t, dir, log, reviewAskRead)
		if n := len(activity.DoorPendingOf(turns, testProjectID, reviewOwners, nil, time.Time{})); n != 1 {
			t.Fatalf("the second claim: %d counts in the state, want 1", n)
		}
	})
	if code != 0 || said != "" {
		t.Errorf("a whole read with a count made mid-scan: exit %d, said %q, shown:\n%s", code, said, out)
	}
}

// BUG (review 1, Opus): a project user's own view drops its open operations past 20 with no word.
// ownShown takes the user's own records through userRecords, whose cap (maxUserRecords) bounds
// what the admin's --activity reads of a project user's answer; on the user's own view, read as
// itself from its own files at no cost of the deploy user's, the cap only hides the 21st
// operation on: a view presented as whole with a gap in it. Each listing should be taken whole
// there (or the cut said).
func TestReview1OpusAProjectUsersViewListsAllItsOpenOperations(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	var before []activity.Entry
	for i := range maxUserRecords + 5 {
		before = append(before, activity.Parse(activity.OpenLine(activity.OpenRunning, activity.Line{T: "2026-12-01T14:02:11.412Z",
			Op: "1764597611." + strconv.FormatInt(int64(0x100000+i), 16), Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid})))
	}
	b, err := activity.Encode(activity.Line{T: "2026-12-01T14:00:00.000Z", As: "devopsy-shop", Project: testProjectID, Kind: activity.KindCompose,
		Phase: activity.PhaseExec, Env: "shop/prod", Verb: "up"}, time.Time{}, activity.MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	answer := []activity.Entry{activity.Parse(strings.TrimSuffix(string(b), "\n"))}
	open := 0
	for _, e := range ownShown(answer, before, nil, "devopsy-shop", strconv.Itoa(os.Getuid())) {
		if e.Open != "" {
			open++
		}
	}
	if open != len(before) {
		t.Errorf("%d open operations of %d shown", open, len(before))
	}
}
