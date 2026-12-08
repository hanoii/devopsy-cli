package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 2 (Mythos) of feat/activity-removals: each test proves a bug it names, failing
// until its fix.

// A --releases remove whose operator is interrupted while it waits for the server's images, its
// start written and its record in place, removed nothing, and its gate is there to find the
// session gone and end it cancelled, as a destroy's does (its own script's end, no record left).
//
// The bug: only a destroy ignores SIGPIPE from its start to its gate. A removal of releases has
// the same gate (lockedGate with an ack, its undo setting cancelled) and dies of SIGPIPE writing
// the gate's marker to the gone session, before the "|| :" after it or the gate's read: no end is
// written, and its record stays, shown cut, until something takes the release lock again.
func TestReview2ReleasesRemovalLeftAtItsImageLockWaitEndsItself(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// The server's image lock held by another session: flock -n 8 fails, and the wait lasts until
	// the busy file goes.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"if [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 8') exit 1 ;;\n    '-w 600 8') waitGone \"$FAKE_LOCK_BUSY\" ;;\n  esac\nfi\nexit 0\n")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_LOCK_BUSY=" + busy}, nil, "@prod", "--releases", "remove", first, "--yes")
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the server's images"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the removal never waited for the server's images:\n%s", said.String())
		}
	}
	records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindReleasesRemove+".*[0-9]"))
	if len(records) != 1 {
		t.Fatalf("the removal's record: %v", records)
	}
	pid, _ := strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("the interrupted removal went on:\n%s", said.String())
	}
	os.Remove(busy)
	for start := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the removal's script %d went on", pid)
		}
	}
	if !fileExists(filepath.Join(base, "releases", first)) {
		t.Fatalf("the abandoned removal removed release %s:\n%s", first, said.String())
	}
	var end *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindReleasesRemove && l.Phase == activity.PhaseEnd && l.Pid == pid {
			end = &l
		}
	}
	left, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindReleasesRemove+".*"))
	if end == nil || end.Result != activity.ResultCancelled && end.Result != activity.ResultFailed || len(end.Changed) != 0 || len(left) != 0 {
		t.Errorf("a removal of releases whose session went at its wait for the server's images, its script gone: its end %+v, its records left %v; want its own end, cancelled, nothing removed, and no record", end, left)
	}
}
