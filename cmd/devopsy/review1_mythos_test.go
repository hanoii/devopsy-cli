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

// Review round 1 (Mythos) of feat/activity-removals: each test fails on the bug its comment names.

// destroyEndOf is the end among ls of the destroy pid ran, nil with none.
func destroyEndOf(ls []activity.Line, pid int) *activity.Line {
	for i, l := range ls {
		if l.Kind == activity.KindDestroy && l.Phase == activity.PhaseEnd && l.Pid == pid {
			return &ls[i]
		}
	}
	return nil
}

// destroyRecordPid is the pid of the one destroy whose record is beside s's server.yaml for env,
// its script's.
func destroyRecordPid(t *testing.T, s *syncSetup, env string) int {
	t.Helper()
	records, _ := filepath.Glob(filepath.Join(destroysOf(s, env), activity.RecordPrefix+activity.KindDestroy+".*[0-9]"))
	if len(records) != 1 {
		t.Fatalf("the destroy's record: %v", records)
	}
	pid, _ := strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
	return pid
}

// Bug: a destroy whose session went while it waited for its locks (its operator's Ctrl-C, the
// usual way to stop one) never gets its end while its environment lives on. Its script dies of
// SIGPIPE writing its gate's marker to the gone session, before the gate's own cancelled, and
// its record beside server.yaml is swept only by the next destroy of that environment, which
// may never come: releases and every other operation go on there, each taking the release lock
// exclusively and sweeping, and the destroy stays a start with no end, listed open by
// --activity for good.
func TestReview1MythosAbandonedDestroyIsEndedWhileItsEnvironmentLives(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// A release lock held by another session: flock -n 9 fails, and the wait lasts until the
	// busy file goes.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"if [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 9') exit 1 ;;\n    '-w '*' 9') waitGone \"$FAKE_LOCK_BUSY\" ;;\n  esac\nfi\nexit 0\n")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_LOCK_BUSY=" + busy}, nil, "@prod", "--destroy", "--yes")
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never waited for the release lock:\n%s", said.String())
		}
	}
	pid := destroyRecordPid(t, s, "prod")
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("the interrupted destroy went on:\n%s", said.String())
	}
	os.Remove(busy)
	for start := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy's script %d went on", pid)
		}
	}
	if !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("the abandoned destroy removed the environment:\n%s", said.String())
	}
	// The environment lives on: its next release takes its release lock exclusively and sweeps.
	s.releaseProd(nil)
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	left, _ := filepath.Glob(filepath.Join(destroysOf(s, "prod"), activity.RecordPrefix+"*"))
	if e == nil || len(left) != 0 {
		t.Errorf("a destroy abandoned at its lock wait, its environment released again since: its end %+v, its records left %v; want its own cancelled, or a cut by the release's sweep, and no record", e, left)
	}
}
