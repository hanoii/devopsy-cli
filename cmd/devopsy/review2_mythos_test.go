package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

// A vet's refusal is not recorded while its caller leaves the door's stderr full and unread: the
// vet's own words go to the door's stderr as they come (runVet), before its verdict is recorded
// (vetVerdict, doorRefuse), and the copy that passes them on is one exec waits for with no
// bound once its WaitDelay closed the vet's pipes. The door stays in the vet's Wait, the vet
// long ended, for as long as its caller holds the pipe, and ends at that write, by SIGPIPE,
// once the caller lets go: the refusal recorded nowhere, and the caller free to read the words
// that came before the pipe filled. The reading end closed is
// TestADoorVetsRefusalIsRecordedWhateverItsStderr's; this is its other half, as the door's own
// words have both (TestADoorRefusalIsRecordedWhateverItsStderr), and a door that took SIGPIPE
// alone would pass that one and still wait here.
//
// Review round 2 (Mythos): fails until a vet's words are held until its refusal is recorded.
func TestADoorVetsRefusalIsRecordedWithItsStderrFull(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	fakeManifest(t, dir, plainManifest("private"), private+":1")
	// The vet says why, marks its end and refuses.
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: not on this server' >&2\n: >\"$0.ended\"\nexit 1\n", 0o755)
	file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
	log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
	write(t, log, "", 0o600)
	write(t, kept, "", 0o600)
	// The door's stderr, a pipe its caller never reads, full.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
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
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
		"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
	c.Stderr = w
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = c.Wait()
		close(done)
	}()
	ended := false
	defer func() {
		if !ended {
			_ = c.Process.Kill()
			<-done
		}
	}()
	// until waits for cond within bound, and says whether it came; the door's end ends the wait.
	until := func(bound time.Duration, cond func() bool) bool {
		for end := time.Now().Add(bound); !cond(); {
			if ended || time.Now().After(end) {
				return cond()
			}
			select {
			case <-done:
				ended = true
			case <-time.After(10 * time.Millisecond):
			}
		}
		return true
	}
	// The vet ended, its words said and its exit the door's to read.
	if !until(startWait, func() bool { _, err := os.Stat(vet + ".ended"); return err == nil }) {
		t.Fatalf("the vet never ended (the door ended: %v), the refusals' log %q", ended, readString(kept))
	}
	recorded := func() bool {
		return readString(kept) != "" && slices.ContainsFunc(activityLinesAt(t, log), func(l activity.Line) bool {
			return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
		})
	}
	// The vet's verdict is the door's to record once the vet ended: ten seconds are far past
	// the second its Wait gives a vet's pipes (WaitDelay).
	if !until(10*time.Second, recorded) {
		t.Errorf("a vet's refusal with the door's stderr full and unread left no record (the door ended: %v): the refusals' log %q, the activity log:\n%s", ended, readString(kept), readString(log))
	}
}
