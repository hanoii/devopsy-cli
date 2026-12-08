package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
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

// Bug: a destroy sweeps its environment's records first thing, before its locks, when what a
// destroy killed outright started may still run and hold that one's record locked (the script's
// children inherit fd 4, as they do the release lock on fd 9: its --destroy-data, its rm -rf).
// The next destroy then takes the record for a live one's, waits for the release lock those
// children hold, removes the environment and never looks again: the cut destroy's start has no
// end, and its record stays beside server.yaml with no destroy left to sweep it. Every other
// kind is swept under the release lock, which nothing a cut operation started still holds.
func TestReview1MythosCutDestroySweptOnceItsChildrenEnded(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The first emptying of mnt holds until the test lets it go.
	hold := filepath.Join(t.TempDir(), "hold")
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n"+testfile.Waits+
		"case \"$*\" in \"run --rm --name devopsy-destroy-\"*) if [ ! -e \"$FAKE_HOLD_DESTROY.go\" ]; then : >\"$FAKE_HOLD_DESTROY\"; waitFor \"$FAKE_HOLD_DESTROY.go\"; fi ;; esac\n"+
		"exec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	env := []string{"FAKE_REAL_FLOCK=" + flock, "FAKE_HOLD_DESTROY=" + hold}
	before := len(activityLines(t, host))
	first, firstSaid := s.start(env, nil, "@prod", "--destroy", "--yes")
	firstDone := make(chan struct{})
	go func() { _ = first.Wait(); close(firstDone) }()
	let := func() { write(t, hold+".go", "", 0o644) }
	defer let()
	for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never emptied its mnt:\n%s", firstSaid.String())
		}
	}
	// Its script killed outright, its --destroy-data left running.
	pid := destroyRecordPid(t, s, "prod")
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// The next destroy, while what the first started still runs: it waits for the release lock.
	second, secondSaid := s.start(env, nil, "@prod", "--destroy", "--yes")
	secondDone := make(chan struct{})
	go func() { _ = second.Wait(); close(secondDone) }()
	for start := time.Now(); !strings.Contains(secondSaid.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			let()
			<-secondDone
			t.Fatalf("the next destroy never waited for the release lock the first's children hold:\n%s", secondSaid.String())
		}
	}
	let()
	for _, c := range []struct {
		name string
		done chan struct{}
		cmd  *exec.Cmd
	}{{"the next destroy", secondDone, second}, {"the first destroy's session", firstDone, first}} {
		select {
		case <-c.done:
		case <-time.After(startWait):
			_ = c.cmd.Process.Kill()
			<-c.done
			t.Fatalf("%s never ended:\n%s\n---\n%s", c.name, firstSaid.String(), secondSaid.String())
		}
	}
	if second.ProcessState.ExitCode() != 0 || fileExists(filepath.Join(s.root, "shop", "prod")) {
		t.Fatalf("the next destroy (%d):\n%s", second.ProcessState.ExitCode(), secondSaid.String())
	}
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	left, _ := filepath.Glob(filepath.Join(destroysOf(s, "prod"), activity.RecordPrefix+"*"))
	if e == nil || e.Result != activity.ResultCut || len(left) != 0 {
		t.Errorf("a destroy killed outright, the next destroy run while its children still ran: its end %+v, its records left %v; want it cut, by the destroy that then removed the environment, and no record", e, left)
	}
}

// Bug: a destroy that fails before its gate (Docker not answering its take of the image lock,
// the environment gone while it waited behind another destroy) took nothing down, and says so
// to its operator ("stays as it was"), yet its end's words are those of a failure past the
// gate: "what it took down may be gone, and --destroy again removes the rest" (destroyWords
// tells no failed end before the gate, which has no step, from one past it).
func TestReview1MythosDestroyFailedBeforeItsGateTookNothingDown(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// Docker not answering the image lock's check: the destroy stops before its gate.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n[ \"$*\" != version ] || { echo 'Cannot connect to the Docker daemon' >&2; exit 1; }\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if code == 0 || !strings.Contains(out, "stays as it was") || !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("the destroy did not stop before its gate (%d):\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultFailed {
		t.Fatalf("a destroy that failed before its gate ends %+v", e)
	}
	if e.Step != "" || strings.Contains(e.Msg, "took down") {
		t.Errorf("a destroy that failed before its gate, nothing taken down (its operator was told %q), ends with step %q and says %q", "stays as it was", e.Step, e.Msg)
	}
}

// Bug: what a destroy removes of a cut one's moved-aside directory is noted only when the line
// saying so reached its session (rm -rf && --say && act_note): with the session gone, the
// usual way a destroy is left, the directory goes with no moved-removed note, and the destroy
// then ends, or is swept, as having changed nothing. A --purge's leftover-removed is written
// the same way (rmdir && --say && note). A result is set before what the script says of it.
func TestReview1MythosMovedAsideRemovedIsNotedWithItsSessionGone(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	moved := base + ".rm." + strconv.Itoa(goneProcess(t))
	write(t, filepath.Join(moved, "shared", "left"), "x", 0o644)
	// An ssh whose destroy session's reader is gone from its start: whatever the script says
	// meets a closed pipe, and its stdin is at its end.
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	gone := filepath.Join(t.TempDir(), "ssh-gone")
	write(t, gone, "#!/bin/sh\nfor a; do s=$a; done\ncase \"$s\" in *--destroy-data*) ;; *) exec "+remote.Quote(filepath.Join(bin, "fakessh"))+" \"$@\" ;; esac\n"+
		"d=$(mktemp -d) && mkfifo \"$d/p\" && exec 8<>\"$d/p\" 7>\"$d/p\" 8<&- || exit 99\nrm -rf \"$d\"\n"+
		remote.Quote(filepath.Join(bin, "fakessh"))+" \"$@\" </dev/null >&7 2>&7\nexit 255\n", 0o755)
	before := len(activityLines(t, host))
	out, _ := s.run([]string{"DEVOPSY_SSH_COMMAND=" + gone}, "@prod", "--destroy", "--yes")
	if fileExists(moved) || !fileExists(base) {
		t.Fatalf("the destroy whose session was gone left %s, or removed %s:\n%s", moved, base, out)
	}
	if notes := notesOf(activityLines(t, host)[before:], activity.KindMovedRemoved, "shop/prod"); len(notes) != 1 {
		t.Errorf("a destroy whose session was gone removed %s, left moved aside by a cut one: its moved-removed notes %+v, want one", filepath.Base(moved), notes)
	}
}
