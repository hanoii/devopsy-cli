package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// readThroughDoor runs the door's read of the activity log since age in a helper process
// (doorComposeHelper), on the log at log ("" for none), env more, and is its exit, stdout past
// its first line, the project's id, which an answer always starts with (none with no id), and
// stderr.
func readThroughDoor(t *testing.T, dir, log, age string, more ...string) (int, string, string) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_ASKED="+doorActivityReadRequest, "DEVOPSY_TEST_DOOR_READ="+age)
	if log != "" {
		c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
	}
	c.Env = append(c.Env, more...)
	var out, errs bytes.Buffer
	c.Stdout, c.Stderr = &out, &errs
	_ = c.Run()
	shown := out.String()
	if shown != "" {
		id, rest, _ := strings.Cut(shown, "\n")
		if id != testProjectID {
			t.Errorf("an answer that starts with no id: %q", shown)
		}
		shown = rest
	}
	return c.ProcessState.ExitCode(), shown, errs.String()
}

// writeActivity appends ls to the log at log, each encoded as the writer does.
func writeActivity(t *testing.T, log string, ls ...activity.Line) {
	t.Helper()
	var b []byte
	for _, l := range ls {
		line, err := activity.Encode(l, time.Now(), activity.MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, line...)
	}
	f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
}

// The door's read shows a project user its project's lines alone, by its id, each as
// activity.ShownTo builds it, then its counts not yet written: never another project's, the
// server's or a former tenant's under its login, nor the admin's session claims or a key's
// comment. With no id it shows no line and says so; with no log it refuses; a second read while
// one is under way is refused for now, recorded as any refusal.
func TestDoorReadShowsItsProjectsLinesAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	now := activity.Time(time.Now())
	writeActivity(t, log,
		activity.Line{T: now, As: "devopsy-shop", Project: testProjectID, Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "up", Op: "1.own", Pid: 7},
		activity.Line{T: now, Project: testProjectID, For: "shop", Kind: activity.KindSSHKeyAdded, Phase: activity.PhaseEnd, Result: activity.ResultOK, Key: "SHA256:abc", Comment: "someone@example.com", By: "admin@example.com", Pid: 9, Op: "2.admin"},
		activity.Line{T: now, As: "devopsy-blog", Project: "00000000000000bb", Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "blog/prod", Verb: "up", Op: "3.other"},
		activity.Line{T: now, As: "devopsy-shop", Project: "00000000000000cc", Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "up", Op: "4.former"},
		activity.Line{T: now, Kind: activity.KindShutdown, Phase: activity.PhaseEnd, Result: activity.ResultOK, Changed: []string{"shop"}, Op: "5.server"},
	)
	// A read asked twice: its first written, its second counted in the project's state.
	for range 2 {
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest,
			"DEVOPSY_TEST_DOOR_ASK="+`{"kind":"read","phase":"note","env":"shop/prod","what":"vars"}`, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("an ask: %v\n%s", err, out)
		}
	}
	code, out, said := readThroughDoor(t, dir, log, "1d")
	var ops, kinds []string
	pending := 0
	for _, raw := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		e := activity.Parse(raw)
		if !e.Parsed || e.Line.Project != testProjectID {
			t.Errorf("a line shown not the project's: %q", raw)
			continue
		}
		if e.Pending != "" {
			pending++
			continue
		}
		ops, kinds = append(ops, e.Line.Op), append(kinds, e.Line.Kind)
		if e.Line.Comment != "" || e.Line.Kind == activity.KindSSHKeyAdded && (e.Line.By != "" || e.Line.Pid != 0) || e.Line.Kind == activity.KindCompose && e.Line.Pid != 7 {
			t.Errorf("a line shown with what it never shows: %q", raw)
		}
	}
	if code != 0 || len(ops) != 3 || strings.Join(ops[:2], " ") != "1.own 2.admin" || kinds[2] != activity.KindRead || pending != 1 || said != "" {
		t.Errorf("the read: exit %d, ops %q, %d pending, said:\n%s\nshown:\n%s", code, ops, pending, said, out)
	}
	if code, out, said := readThroughDoor(t, dir, log, "1d", "DEVOPSY_TEST_DOOR_READ_NO_ID=1"); code != 0 || out != "" || said == "" {
		t.Errorf("no id: exit %d, shown %q, said %q", code, out, said)
	}
	if code, out, said := readThroughDoor(t, dir, "", "1d"); code != doorAskRefused || out != "" || said == "" {
		t.Errorf("no log: exit %d, shown %q, said %q", code, out, said)
	}
	// Another read under way: refused for now, its refusal recorded.
	lock, err := pathlock.Take(doorReadLockOf(filepath.Join(dir, "turns", testProjectID)), "", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := len(activityLinesAt(t, log))
	code, out, said = readThroughDoor(t, dir, log, "1d")
	lock.Close()
	ls := activityLinesAt(t, log)[before:]
	if code != doorAskRefused || out != "" || said == "" || len(ls) != 1 || ls[0].Kind != activity.KindDoorRefused || ls[0].Asked != doorActivityReadRequest {
		t.Errorf("a second read at once: exit %d, shown %q, lines %+v, said:\n%s", code, out, ls, said)
	}
}

// A read shows the newest of its project's lines within its budget and its scan's deadline,
// and says once that older ones were left out, by its cause: its budget, its deadline, or a
// rotated file that did not read, the admin's; a reader that stops reading is no door held: it
// ends at its timer.
func TestDoorReadKeepsTheNewestWithinItsBounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	now := activity.Time(time.Now())
	// More than a read shows, the last line the newest.
	var ls []activity.Line
	for i := range activityReadMax/100 + 1000 {
		ls = append(ls, activity.Line{T: now, As: "devopsy-shop", Project: testProjectID, Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod",
			Verb: "exec", Service: strings.Repeat("s", 40), Op: fmt.Sprintf("1764597611.%06d", i)})
	}
	writeActivity(t, log, ls...)
	code, out, said := readThroughDoor(t, dir, log, "1d")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	last := activity.Parse(lines[len(lines)-1])
	if code != 0 || len(out) > activityReadMax || last.Line.Op != ls[len(ls)-1].Op || len(lines) >= len(ls) || said == "" {
		t.Errorf("past the budget: exit %d, %d bytes, %d lines of %d, last %q, said %q", code, len(out), len(lines), len(ls), last.Line.Op, said)
	}
	// Its deadline already passed: the live log, cut, gives none.
	code, out, deadline := readThroughDoor(t, dir, log, "1d", "DEVOPSY_TEST_DOOR_READ_WAIT=1ns")
	if code != 0 || out != "" || deadline == "" || deadline == said {
		t.Errorf("past the deadline: exit %d, %d bytes shown, said %q, past the budget %q", code, len(out), deadline, said)
	}
	// Well within both bounds, its one rotated file within the age no gzip stream: a fault the
	// admin's, said for the admin by its code, never as a limit of the read's.
	unreadDir := t.TempDir()
	unreadLog := filepath.Join(unreadDir, "activity.log")
	writeActivity(t, unreadLog, shopLine(time.Now(), "2.live"))
	if err := testfile.Write(unreadLog+".1.gz", []byte("no gzip stream\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	code, out, unread := readThroughDoor(t, unreadDir, unreadLog, "1d")
	if code != 0 || len(activityEntries(out)) != 1 || !strings.Contains(unread, report.ActivityUnread.ID) || unread == said || unread == deadline {
		t.Errorf("a rotated file that does not read: exit %d, shown %q, said %q", code, out, unread)
	}
	// Its reader reads nothing: the door ends at its timer, well before a test's bound, with the
	// code of a wait that ran out.
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_ASKED="+doorActivityReadRequest, "DEVOPSY_TEST_DOOR_READ=1d", "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_READ_STOP=300ms")
	if _, err := c.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
		if c.ProcessState.ExitCode() != doorWaitRanOut {
			t.Errorf("a reader that reads nothing: the door exited %d after %s", c.ProcessState.ExitCode(), time.Since(start))
		}
	case <-time.After(startWait):
		c.Process.Kill()
		t.Errorf("a reader that reads nothing held the door past %s", startWait)
	}
}

// vetsRead is a project user's claim of a read of its variables, which the door writes the
// first time in an hour and counts after.
const vetsRead = `{"kind":"read","phase":"note","env":"shop/prod","what":"vars"}`

// askThroughDoor asks the door for the line ask on the log at log, as a project user's devopsy does
// (--door activity), in a helper process (doorComposeHelper).
func askThroughDoor(t *testing.T, dir, log, ask string) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest, "DEVOPSY_TEST_DOOR_ASK="+ask, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("an ask: %v\n%s", err, out)
	}
}

// heldPos is how far the process pid has read its file at path (its fdinfo's pos), false
// where it holds it open no more.
func heldPos(pid int, path string) (int64, bool) {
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

// procState is the process pid's state (/proc's: T stopped, Z ended), 0 where it reads none.
func procState(pid int) byte {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if i := bytes.LastIndexByte(b, ')'); err == nil && i > 0 && len(b) > i+2 {
		return b[i+2]
	}
	return 0
}

// writeOtherProjects writes the log's rotated file .1, of now, with n lines of another project's
// alone: a read keeps none of them, and scanning them takes it a while.
func writeOtherProjects(t *testing.T, log string, n int) {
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

// readStoppedMidScan runs the door's read of the log at log since a day in a helper
// process, stops it once its scan has read the live log whole and is in the rotated .1
// (writeOtherProjects: the read's first look at its counts behind it, its second ahead), runs mid
// while it is stopped, lets it go on, and is its exit, stdout and stderr.
func readStoppedMidScan(t *testing.T, dir, log string, mid func()) (int, string, string) {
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
		livePos, liveHeld := heldPos(pid, log)
		rotPos, rotHeld := heldPos(pid, log+".1")
		if !liveHeld || livePos < live.Size() || !rotHeld {
			if procState(pid) == 'Z' {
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
		for procState(pid) != 'T' {
			if time.Now().After(deadline) {
				t.Fatal("the read never stopped")
			}
			time.Sleep(time.Millisecond)
		}
		// Stopped: where it is now is where it stays until it goes on.
		livePos, liveHeld = heldPos(pid, log)
		rotPos, rotHeld = heldPos(pid, log+".1")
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

// countsShown are the lines of out, a read's answer, that carry a count: a count not yet
// written, or the line a count was written as.
func countsShown(out string) []activity.Entry {
	var es []activity.Entry
	for _, raw := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if e := activity.Parse(raw); e.Parsed && e.Line.Count > 0 {
			es = append(es, e)
		}
	}
	return es
}

// shopOwners name the test's project user's turns' directory, as the deploy user's flush reads
// them.
func shopOwners(name string) (activity.DoorOwner, bool) {
	return activity.DoorOwner{Who: activity.DoorWho{As: "devopsy-shop", Project: testProjectID}, Caps: activity.DoorCapsOf(0), Level: "shop/"}, name == testProjectID
}

// shopLine is a line of the door's test project's own at at, op its id.
func shopLine(at time.Time, op string) activity.Line {
	return activity.Line{T: activity.Time(at), As: "devopsy-shop", Project: testProjectID, Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "exec",
		Service: strings.Repeat("s", 40), Op: op, Pid: 7}
}

// A read looks at its project's counts not yet written, and its mark of a wait given up, once,
// before its scan, and shows each once. A line the scan reads pays the row looked at that it
// wrote (activity.Pays): a count's line the row of its own name (its key and its hour), whatever
// either's count, the line being what was written; a lock-gave-up line of the door's, written no
// earlier than the mark, the mark's row. A count whose line the deploy user's flush writes past
// where the scan read is shown as the read found it owed; one the project's own requests make
// meanwhile is for the next read, and a read whole within its bounds says nothing was left out.
func TestDoorReadLooksAtItsCountsOnce(t *testing.T) {
	t.Parallel()
	t.Run("flushed mid-scan", func(t *testing.T) {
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
		// The control: a read with nothing between its two looks shows the count once.
		if code, out, _ := readThroughDoor(t, dir, log, "1d"); code != 0 || len(countsShown(out)) != 1 || countsShown(out)[0].Pending == "" {
			t.Fatalf("the control: exit %d, counts %+v, shown:\n%s", code, countsShown(out), out)
		}
		writeOtherProjects(t, log, 150000)
		g := activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}
		code, out, said := readStoppedMidScan(t, dir, log, func() {
			// The deploy user's flush, as a sweep runs it: the count's line appended, then the count
			// taken off the state.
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
		if got := countsShown(out); code != 0 || len(got) != 1 {
			t.Errorf("a count flushed mid-scan: exit %d, %d counts shown (want 1), said %q, shown:\n%s", code, len(got), said, out)
		}
	})
	t.Run("counted mid-scan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		log := filepath.Join(dir, "activity.log")
		turns := filepath.Join(dir, "turns")
		write(t, log, "", 0o600)
		// Its first claim written: nothing counted at the read's start.
		askThroughDoor(t, dir, log, vetsRead)
		writeOtherProjects(t, log, 150000)
		code, out, said := readStoppedMidScan(t, dir, log, func() {
			// The same claim again, counted, while the read scans.
			askThroughDoor(t, dir, log, vetsRead)
			if n := len(activity.DoorPendingOf(turns, testProjectID, shopOwners, nil, time.Time{})); n != 1 {
				t.Fatalf("the second claim: %d counts in the state, want 1", n)
			}
		})
		if code != 0 || said != "" {
			t.Errorf("a whole read with a count made mid-scan: exit %d, said %q, shown:\n%s", code, said, out)
		}
	})
	t.Run("written as it was, read mid-scan", func(t *testing.T) {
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
	})
	t.Run("grown, then written, read mid-scan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		log := filepath.Join(dir, "activity.log")
		turns := filepath.Join(dir, "turns")
		state := filepath.Join(turns, testProjectID, "state")
		write(t, log, "", 0o600)
		// Its first claim written, its second counted in the project's state.
		askThroughDoor(t, dir, log, vetsRead)
		askThroughDoor(t, dir, log, vetsRead)
		past := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
		// setCount sets the state's one count to n, in the past hour, its last at the n-th minute.
		setCount := func(n int) {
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
				c.(map[string]any)["count"] = n
				c.(map[string]any)["last"] = activity.Time(past.Add(time.Duration(n) * time.Minute))
			}
			b, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			write(t, state, string(b), 0o600)
		}
		setCount(1)
		fillLiveLog(t, log, 150000)
		g := activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}
		code, out, said := readStoppedInTheLiveLog(t, dir, log, func() {
			// Past the read's look: the same request counted again in that hour, then its line
			// written by the deploy user's flush, appended where the scan is still to read.
			setCount(2)
			g.FlushDoorTurns(turns, shopOwners, nil, testProjectID, time.Time{})
			var written []activity.Line
			for _, l := range activityLinesAt(t, log) {
				if l.Count > 0 {
					written = append(written, l)
				}
			}
			if len(written) != 1 || written[0].Count != 2 || len(activity.DoorPendingOf(turns, testProjectID, shopOwners, nil, time.Time{})) != 0 {
				t.Fatalf("the flush: count lines written %+v, state:\n%s", written, readString(state))
			}
		})
		got := countsShown(out)
		total := 0
		for _, e := range got {
			total += e.Line.Count
		}
		if code != 0 || len(got) != 1 || total != 2 {
			t.Errorf("a count grown then flushed mid-scan: exit %d, %d counts shown adding up to %d (want 1, of 2), said %q, shown:\n%s", code, len(got), total, said, out)
		}
	})
	t.Run("a mark written, read mid-scan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		log := filepath.Join(dir, "activity.log")
		turns := filepath.Join(dir, "turns")
		write(t, log, "", 0o600)
		// The project's state and directory, by a claim written.
		askThroughDoor(t, dir, log, vetsRead)
		// A wait for the project's turn that ran out, its line not written yet.
		write(t, filepath.Join(turns, testProjectID, activity.DoorGaveUp), "", 0o600)
		fillLiveLog(t, log, 150000)
		g := activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}
		gaveUp := func(ls []activity.Line) int {
			n := 0
			for _, l := range ls {
				if l.Kind == activity.KindLockGaveUp {
					n++
				}
			}
			return n
		}
		code, out, said := readStoppedInTheLiveLog(t, dir, log, func() {
			// Past the read's look: the deploy user's flush turns the project, which writes the
			// mark's line and takes the mark.
			g.FlushDoorTurns(turns, shopOwners, nil, testProjectID, time.Time{})
			if _, err := os.Lstat(filepath.Join(turns, testProjectID, activity.DoorGaveUp)); err == nil || gaveUp(activityLinesAt(t, log)) != 1 {
				t.Fatalf("the flush: the mark left (%v), %d lock-gave-up lines written", err, gaveUp(activityLinesAt(t, log)))
			}
		})
		var shown []activity.Line
		for _, e := range activityEntries(out) {
			shown = append(shown, e.Line)
		}
		if n := gaveUp(shown); code != 0 || n != 1 {
			t.Errorf("a mark written mid-scan: exit %d, shown %d times (want 1), said %q, shown:\n%s", code, n, said, out)
		}
	})
}

// A read whose own lock cannot be taken for what the door keeps (its directory of the projects'
// turns no directory, as a disk with no room or no inode left fails the lock's first making)
// is refused with no path of the deploy user's said to the project user, the whole error in the
// refusals' log alone, as every failure on what the door keeps for its users is said
// (doorSide.startFailed, internals/door.md).
func TestDoorReadLockThatFailsNamesNoPathOfTheDeployUsers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	writeActivity(t, log, shopLine(time.Now(), "1.own"))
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

// fillLiveLog appends n lines of another project's alone to the live log at log: a read keeps
// none of them, and scanning them takes it a while.
func fillLiveLog(t *testing.T, log string, n int) {
	t.Helper()
	b, err := activity.Encode(activity.Line{T: activity.Time(time.Now()), As: "devopsy-blog", Project: "00000000000000bb", Kind: activity.KindCompose,
		Phase: activity.PhaseExec, Env: "blog/prod", Verb: "up", Op: "1764597611.0000bb", Service: strings.Repeat("s", 100)}, time.Now(), activity.MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(bytes.Repeat(b, n)); err != nil {
		t.Fatal(err)
	}
}

// readStoppedInTheLiveLog runs the door's read of the log at log since a day in a helper process,
// stops it once its scan is in the live log and short of its end (its one look at the project's
// counts behind it), runs mid while it is stopped, lets it go on, and is its exit, stdout and
// stderr: what mid appends to the live log the scan then reads.
func readStoppedInTheLiveLog(t *testing.T, dir, log string, mid func()) (int, string, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("it reads where a process is in a file from /proc")
	}
	live, err := os.Stat(log)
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
	for deadline := time.Now().Add(startWait); ; {
		if time.Now().After(deadline) {
			t.Fatal("the read was never caught in the live log")
		}
		pos, held := heldPos(pid, log)
		if !held || pos == 0 {
			if procState(pid) == 'Z' {
				t.Fatal("the read ended before it was caught")
			}
			time.Sleep(time.Millisecond)
			continue
		}
		if pos >= live.Size() {
			t.Fatal("the read was caught at the live log's end: make it longer")
		}
		if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		for procState(pid) != 'T' {
			if time.Now().After(deadline) {
				t.Fatal("the read never stopped")
			}
			time.Sleep(time.Millisecond)
		}
		if pos, held = heldPos(pid, log); !held || pos >= live.Size() {
			t.Fatalf("the read stopped elsewhere: the live log at %d of %d (%v)", pos, live.Size(), held)
		}
		break
	}
	mid()
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	done = true
	return c.ProcessState.ExitCode(), out.String(), errs.String()
}

// A read whose live log does not open (its owner or its mode changed, which --server-setup puts
// back) is refused for the admin, by W0018, as every file of the log that does not read: the
// project user is told to pass the code on, and what failed is kept in the refusals' log.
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
	if !strings.Contains(said, report.ActivityUnread.ID) {
		t.Errorf("a log that does not open: the refusal says no W0018 for the admin:\n%s", said)
	}
	if kept := readString(filepath.Join(dir, "refused.log")); !strings.Contains(kept, log) {
		t.Errorf("the refusals' log does not hold what failed:\n%s", kept)
	}
}
