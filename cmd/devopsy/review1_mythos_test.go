package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 1 (Mythos) of the door's lines. A test that fails names its bug.

// What a wait for a project's turn says is devopsy's own line on the session: proven with the
// session's token, as every line the door says is, so the door's client and the operator's
// devopsy read it as devopsy's and not as a tool's output.
//
// BUG (review 1): doorLines.take says the wait through a copy of the logger that writes to its
// heldWriter, which is no report.Prover: the logger then writes the wait's lines as plain
// bytes, and the door's own writer (errOut) passes plain bytes on as a tool's output. The
// wait's start and its end reach the session with no proof: at the operator's terminal a row
// of the server's (not devopsy's own, unpainted), and in an ask that holds what the door said
// only "other words", against Conventions' Output (a line devopsy says in a session carries
// the session's proof, put by the one writer, never by a caller).
func TestReview1ATurnsWaitIsProven(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o600)
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	hold, err := pathlock.Take(filepath.Join(turns, "lock"), "test", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The session's stderr as the door writes it: a writer that proves devopsy's own lines.
	session := &lockedBuffer{}
	said := func() string { return readProven([]byte(session.String()), proofToken) }
	w := newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: turns, caps: activity.DoorCapsOf(0), bound: newSharedBound(time.Minute), say: report.New(report.Proving(session, proofToken), false, 0)})
	done := make(chan error, 1)
	go func() {
		l := w.line(activity.KindCompose)
		l.Verb = "up"
		_, err := w.fact(l)
		done <- err
	}()
	for start := time.Now(); !strings.Contains(said(), "waiting for"); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > startWait {
			hold.Close()
			t.Fatal("the turn never waited")
		}
	}
	hold.Close()
	if err := <-done; err != nil {
		t.Fatalf("the turn: %v", err)
	}
	got := said()
	if !strings.Contains(got, "[P:devopsy: waiting for another request's write to the server's activity log") {
		t.Errorf("the wait's start is not proven on the session:\n%s", got)
	}
	// Nothing of devopsy's is left outside a proven line.
	plain := got
	for {
		i := strings.Index(plain, "[P:")
		if i < 0 {
			break
		}
		j := strings.Index(plain[i:], "]")
		if j < 0 {
			break
		}
		plain = plain[:i] + plain[i+j+1:]
	}
	if strings.Contains(plain, report.Prefix) {
		t.Errorf("lines of the wait reach the session with no proof:\n%s", plain)
	}
}

// A wait for a project's turn says its bound as every wait does, in whole seconds: 10 seconds
// with nothing else bounding the request.
//
// BUG (review 1): doorLines.take makes a deadline of its bound and then gives its wait what is
// left until that deadline, microseconds less than the bound, which boundWords writes as Go
// writes a duration: "waiting for ..., up to 9.999990791s", and a wait that runs out "did not
// end in 9.999990791s" in the refusal's line and in refused.log.
func TestReview1ATurnsWaitSaysItsBoundInSeconds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o600)
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	hold, err := pathlock.Take(filepath.Join(turns, "lock"), "test", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	said := &lockedBuffer{}
	w := newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: turns, caps: activity.DoorCapsOf(0), say: report.New(said, false, 0)})
	done := make(chan error, 1)
	go func() {
		l := w.line(activity.KindCompose)
		l.Verb = "up"
		_, err := w.fact(l)
		done <- err
	}()
	for start := time.Now(); !strings.Contains(said.String(), "waiting for"); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > startWait {
			hold.Close()
			t.Fatal("the turn never waited")
		}
	}
	hold.Close()
	if err := <-done; err != nil {
		t.Fatalf("the turn: %v", err)
	}
	if want := "waiting for another request's write to the server's activity log, up to 10 seconds\n"; !strings.Contains(said.String(), want) {
		t.Errorf("the wait said:\n%swant:\n%s", said.String(), want)
	}
}
