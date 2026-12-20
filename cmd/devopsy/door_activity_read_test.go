package main

import (
	"bytes"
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
)

// readThroughDoor runs the door's read of the activity log since age in a helper process
// (doorComposeHelper), on the log at log ("" for none), env more, and is its exit, stdout and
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
	return c.ProcessState.ExitCode(), out.String(), errs.String()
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
// and says once that older ones were left out; a reader that stops reading is no door held: it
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
	if code, out, said := readThroughDoor(t, dir, log, "1d", "DEVOPSY_TEST_DOOR_READ_WAIT=1ns"); code != 0 || out != "" || said == "" {
		t.Errorf("past the deadline: exit %d, %d bytes shown, said %q", code, len(out), said)
	}
	// Its reader reads nothing: the door ends at its timer, well before a test's bound.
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
		if c.ProcessState.ExitCode() != 1 {
			t.Errorf("a reader that reads nothing: the door exited %d after %s", c.ProcessState.ExitCode(), time.Since(start))
		}
	case <-time.After(startWait):
		c.Process.Kill()
		t.Errorf("a reader that reads nothing held the door past %s", startWait)
	}
}
