package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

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

// A count the read looked at, grown before its hour's line was written, is shown twice: the read
// looks at its project's counts once, before its scan, and a count line the scan reads pays a
// count looked at only where its count and last are the same (activity.Pays, paidKey). A count
// of the running hour (so far, 1, at the look) counted again in that hour (2), whose hour then
// ends and whose line a flush writes before the scan reaches the live log's end, is shown as
// the line's 2 and again as the look's 1 so far: one count shown twice, its requests counted
// twice. The test cannot make an hour end, so the count's hour is a past one, which the read
// pays as it pays one of the running hour.
//
// Review round 2 (Opus): fails until a count line pays a count of its own name (key and hour)
// that it covers, whatever its count.
func TestDoorReadShowsAGrownCountOnce(t *testing.T) {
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
}

// A wait given up whose mark the read looked at, and whose line a turn writes before the scan
// reaches the live log's end, is shown twice: the mark as a count not yet written (its time the
// mark's) and its lock-gave-up line as written (its time the turn's). A count line pays a count
// looked at (activity.Pays), but nothing pays a mark: a lock-gave-up line has no count.
//
// Review round 2 (Opus): fails until a lock-gave-up line of the project's that the scan reads,
// newer than the mark, pays the mark looked at.
func TestDoorReadShowsAMarkWrittenMidScanOnce(t *testing.T) {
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
}

// A vet's refusal is said before it is recorded: the vet's own words go to the door's stderr as
// they come (runVet), before its verdict, which the door records then says (doorRefuse, in
// vetVerdict). A caller that closed its reading end of the door's stderr ends the door at the
// vet's first word (Go's SIGPIPE on a write to fd 2), and neither the refusals' log nor the
// activity log keeps the refusal; one that reads the vet's words can end its sudo, and the door
// with it, before the vet exits and its refusal is recorded, having read why it was refused.
// The control: the same refusal with its stderr read is recorded, the vet's words said first.
//
// Review round 2 (Opus): fails until a vet's words are held until its refusal is recorded (as
// the door's own words are while it holds a lock, heldOut), or the door takes SIGPIPE.
func TestADoorVetsRefusalIsRecordedWhateverItsStderr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	fakeManifest(t, dir, plainManifest("private"), private+":1")
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: not on this server' >&2\nexit 1\n", 0o755)
	file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
	log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
	run := func(closed bool) (string, string, []activity.Line) {
		write(t, log, "", 0o600)
		write(t, kept, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
			"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
		var said bytes.Buffer
		if closed {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			defer w.Close()
			c.Stderr = w
		} else {
			c.Stderr = &said
		}
		_ = c.Run()
		return c.ProcessState.String(), said.String(), activityLinesAt(t, log)
	}
	refused := func(ls []activity.Line) bool {
		return slices.ContainsFunc(ls, func(l activity.Line) bool {
			return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
		})
	}
	if state, said, ls := run(false); !refused(ls) || readString(kept) == "" || !strings.HasPrefix(said, "vetted.x: not on this server") {
		t.Fatalf("the control (%s): lines %+v, refusals' log %q, said:\n%s", state, ls, readString(kept), said)
	}
	if state, _, ls := run(true); !refused(ls) || readString(kept) == "" {
		t.Errorf("a vet's refusal with the door's stderr closed (the door: %s): lines %+v, refusals' log %q", state, ls, readString(kept))
	}
}
