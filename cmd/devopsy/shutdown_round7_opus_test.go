package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 7 (Opus), a bug: a project user's own hold (userGate) is opened by the start that
// closed it once that user's projects ended (userDone), else by a start's end, which opens every
// hold left (userGates); a cut start keeps them all. A hold a cut start left, for a user with
// nothing to start at the next start (its container up before the cut, and live-restore keeping
// it up through Docker's restart), is opened by nothing but that next start's end: that user's
// changes wait for every other project user's start, a hung one's to the start's bound, though a
// project user's start is to hold off no one else's.
//
// Here the start after a shutdown is cut once the gate opened, blog-prod's container up while its
// compose start still waits, shop-prod's start hung; the start after it (Docker's restart) has
// only shop-prod to start, which hangs again: once the gate opened, devopsy-blog's own hold must
// be open too.
func TestShutdownHoldLeftByACutStartNotHeldByAnotherUsersStart(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	s.wait = 50 * time.Millisecond
	blogStart, shopStart := "compose -p blog-prod start -- web", "compose -p shop-prod start -- web"
	f.mu.Lock()
	// Ended by the cut alone.
	never := make(chan struct{})
	f.hold = map[string]chan struct{}{blogStart: never, shopStart: never}
	f.during = func(what string) {
		if what != blogStart {
			return
		}
		// Compose started blog-prod's container, and waits on.
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.cs {
			if c.ID == "b1" {
				c.Running = true
			}
		}
	}
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.start(ctx); close(done) }()
	began := awaitEvent(f, "begin "+blogStart, startWait)
	opened := false
	for deadline := time.Now().Add(startWait); began && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if opened = !gateClosed(s.gate); opened {
			break
		}
	}
	cancel()
	<-done
	if !began || !opened || !gateHolds(s.gate, "devopsy-blog") {
		t.Fatalf("the first start: blog-prod's start began %v, the gate opened %v, devopsy-blog's hold kept by the cut %v: %v\n%s", began, opened, gateHolds(s.gate, "devopsy-blog"), f.events, out.String())
	}

	// Docker's restart runs the start again: shop-prod alone is down, and its start hangs.
	hung := make(chan struct{})
	f.mu.Lock()
	f.during, f.events = nil, nil
	f.hold = map[string]chan struct{}{shopStart: hung}
	f.mu.Unlock()
	ended := make(chan struct{})
	go func() { s.start(context.Background()); close(ended) }()
	began = awaitEvent(f, "begin "+shopStart, startWait)
	opened = false
	for deadline := time.Now().Add(startWait); began && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if opened = !gateClosed(s.gate); opened {
			break
		}
	}
	held := gateHolds(s.gate, "devopsy-blog")
	close(hung)
	<-ended
	if !began || !opened {
		t.Fatalf("the second start: shop-prod's start began %v, the gate opened %v: %v\n%s", began, opened, f.events, out.String())
	}
	if held {
		t.Errorf("devopsy-blog, with nothing to start, kept from every change by its hold a cut start left, while devopsy-shop's start hangs: %v\n%s", f.events, out.String())
	}
	if left := userGates(s.gate); len(left) > 0 {
		t.Errorf("holds left after the start ended: %v", left)
	}
}

// readFails is fakeShutdownDocker whose read of the record's containers fails, Docker having
// answered its info.
type readFails struct{ *fakeShutdownDocker }

func (f readFails) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids != nil {
		return nil, errors.New("docker inspect: exit status 1")
	}
	return f.fakeShutdownDocker.containers(ctx, ids)
}

// Review round 7 (Opus), a bug: a start with no shutdown before it (a record left, Docker
// restarted) finds the gate open and closes it before it reads the record's containers; when
// that read fails, not cut, it keeps the gate closed and the record whole, as for a gate a stop
// closed. There was no shutdown's hold to keep: every release and other change on the server then
// waits 15 minutes and fails with W0017 until --server-setup, where none waited before that start.
//
// Here the record left keeps whoami-prod's container and the gate is open; the start's read of it
// fails: the gate must be open after it, as it found it.
func TestShutdownStartWhoseReadFailsLeavesAnOpenGateOpen(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	for _, c := range f.cs {
		if c.ID == "e1" {
			c.Running = false
		}
	}
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"e1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	s.docker = readFails{f}
	s.start(context.Background())
	data, _ := os.ReadFile(s.record)
	if !slices.Equal(shutdown.ParseRecord(data), []string{"e1"}) {
		t.Fatalf("the record after a failed read: %v, want it whole\n%s", shutdown.ParseRecord(data), out.String())
	}
	if gateClosed(s.gate) {
		t.Errorf("a start with no shutdown before it, whose read of the record failed, left the gate it found open closed: every change on the server waits, then fails, until --server-setup\n%s", out.String())
	}
}
