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
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 1 (Mythos) of feat/activity-syncs: what the review tested, a failing test for
// each bug its comment names.

// mythosNotes are the notes of kind on env among ls.
func mythosNotes(ls []activity.Line, kind, env string) []activity.Line {
	var notes []activity.Line
	for _, l := range ls {
		if l.Kind == kind && l.Env == env && l.Phase == activity.PhaseNote {
			notes = append(notes, l)
		}
	}
	return notes
}

// mythosEnd is the last end of kind on env among ls, nil with none.
func mythosEnd(ls []activity.Line, kind, env string) *activity.Line {
	for i := len(ls) - 1; i >= 0; i-- {
		if l := ls[i]; l.Kind == kind && l.Env == env && l.Phase == activity.PhaseEnd {
			return &ls[i]
		}
	}
	return nil
}

// Bug: settleStops takes a record's first line with no mark for a copy that went in whole, its
// services still to make (the branch's fix for a reset cut while making them). A holder killed
// outright between its prepare's write of that line, for a child with no container, and the
// copy's first write leaves the same line with nothing copied: the next command that locks the
// child (here a snapshot) makes its services, noted started-again as left stopped by an
// operation cut off, though the sync stopped none, the child was down before it, and its own
// end, swept, says nothing changed. internals/syncs.md: a sync that wrote nothing starts again
// only what it stopped itself, and no later sync creates a missing service.
func TestReview1MythosFirstLineOfAHolderCutBeforeItsCopyMakesServices(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	held := filepath.Join(t.TempDir(), "held")
	write(t, filepath.Join(s.dot, "capabilities", "data", "prepare"), "#!/bin/sh\n"+testfile.Waits+
		`if [ "$1" = child ] && [ -n "${FAKE_HELD:-}" ]; then : >"$FAKE_HELD"; waitFor "$FAKE_HELD.go" 20; fi`+"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The child taken down on purpose: none of its services has a container.
	if out, code := s.run(nil, "@dev", "down", "--remove-orphans"); code != 0 {
		t.Fatalf("dev down (%d):\n%s", code, out)
	}
	if left := fakeDown(s, "shop-dev"); strings.Join(left, " ") != "app db" {
		t.Fatalf("dev's services after its down: %q down", left)
	}
	dev := filepath.Join(s.root, "shop", "dev")

	cmd, out := s.start([]string{"FAKE_HELD=" + held}, nil, "@dev", "--sync", "--yes")
	waitFile(t, held, "the child's prepare hook", startWait, out.String)
	if rec := readString(filepath.Join(dev, remote.SyncStateFile)); rec != "first\n" {
		t.Fatalf("the record in the child's prepare: %q, want its first line alone", rec)
	}
	// The holder killed outright (a reboot, the OOM killer) in its prepare, by its record's pid.
	holder := 0
	for _, r := range activity.Records(dev) {
		if r.Kind == activity.KindSync && !r.New && !r.Taken {
			holder = r.Pid
		}
	}
	if holder == 0 {
		t.Fatalf("no record of the holder in %s", dev)
	}
	if err := syscall.Kill(holder, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) || fileExists(filepath.Join(dev, remote.SyncStartedFile)) || fileExists(filepath.Join(dev, remote.SyncTakenFile)) {
		t.Fatalf("the killed holder's sync wrote into the child: the case is not staged\n%s", out.String())
	}
	s.logs()

	before := len(activityLines(t, host))
	next, code := s.run(nil, "@dev", "--snapshot")
	if code != 0 {
		t.Fatalf("the snapshot after the killed holder (%d):\n%s", code, next)
	}
	ls := activityLines(t, host)[before:]
	if l := mythosEnd(ls, activity.KindSync, "shop/dev"); l == nil || l.Result != activity.ResultCut || l.At != activity.AtBefore {
		t.Fatalf("the killed holder's end: %+v, want cut before its copy\n%s", l, next)
	}
	docker, _ := s.logs()
	if left := fakeDown(s, "shop-dev"); strings.Join(left, " ") != "app db" || len(mythosNotes(ls, activity.KindStartedAgain, "shop/dev")) > 0 {
		t.Errorf("a child down before a sync that copied nothing has its services made by the next snapshot: %q still down, started-again notes %+v\n%s\n%s",
			left, mythosNotes(ls, activity.KindStartedAgain, "shop/dev"), next, docker)
	}
}

// Bug: a push interrupted once it stopped the parent's services (its session gone, the
// watcher's signal), whose start of them again then fails, ends cancelled, "the copy to <child>
// cancelled before anything was copied", with no down on its end and no left-down note:
// resultOf reads changed as the copy's first write alone, and finish passes what is down only
// after a complete copy. The parent's services stay down under an end that says nothing live
// changed (docs/activity.md's cancelled), where internals/activity.md has an end carry what it
// left down whatever its result.
func TestReview1MythosPushCancelledWithTheParentsServicesDown(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The parent's stop alone held, once its services are stopped: the child's is not.
	held := filepath.Join(t.TempDir(), "stopped")
	write(t, s.log+".shop-prod", "FAKE_STOPPED_WAIT="+held+"\n", 0o644)
	before := len(activityLines(t, host))
	cmd, out := s.start([]string{"FAIL_START=shop-prod"}, nil, "@dev", "--sync", "--yes")
	waitFile(t, held, "the push's stop of the parent's services", startWait, out.String)
	push, err := strconv.Atoi(strings.TrimSpace(readString(held)))
	if err != nil {
		t.Fatalf("the push's pid: %v", err)
	}
	// The push's devopsy interrupted, as the watcher of its session gone does it.
	if err := syscall.Kill(push, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if left := fakeDown(s, "shop-prod"); len(left) == 0 {
		t.Fatalf("the parent's services all run: the case is not staged\n%s", out.String())
	}
	ls := activityLines(t, host)[before:]
	end := mythosEnd(ls, activity.KindPush, "shop/prod")
	if end == nil {
		t.Fatalf("no end of the push:\n%s", out.String())
	}
	if end.Result == activity.ResultFailed && end.Step == pushCopy {
		t.Fatalf("the push copied before its interrupt (%s %s): the case is not staged\n%s", end.Result, end.Step, out.String())
	}
	if len(end.Down) == 0 || len(mythosNotes(ls, activity.KindLeftDown, "shop/prod")) == 0 {
		t.Errorf("a push interrupted with the parent's services stopped, their start failing, ends %s (%q) with down %v and %d left-down notes: %v stay down\n%s",
			end.Result, end.Msg, end.Down, len(mythosNotes(ls, activity.KindLeftDown, "shop/prod")), fakeDown(s, "shop-prod"), out.String())
	}
}

// Bug: the sweep words a holder cut after its prepare as cut "before anything was copied:
// nothing changed" when another's mark is on the child (an import's that did not complete,
// which a sync runs on to complete it): remote.CutLines prints what was left stopped only with
// no mark there (its elif), so sweptAt never sees the holder's own lines. What the holder
// stopped itself stays down, and under a mark no settle starts it (settleStops).
func TestReview1MythosSweepOfAHoldersStopsUnderAnothersMark(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	base := t.TempDir()
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, remote.IncompleteLine("2026-11-30 09:00:00", "db", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial"), 0o600)
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(mark, earlier, earlier); err != nil {
		t.Fatal(err)
	}
	// The import's stop of db, then the holder's own of app, by its op.
	write(t, filepath.Join(base, remote.SyncStateFile), "stop db\nstop app\nown 1764597611.3fa2c1 app\n", 0o600)
	l := sweptRecord(t, env, host, base, activity.KindSync, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1","parent":"vm1:prod"`)
	if l.At != activity.AtStopped || strings.Contains(l.Msg, "nothing changed") {
		t.Errorf("a holder cut with what it stopped down, under an import's mark: at %q, %q; want %q", l.At, l.Msg, activity.AtStopped)
	}
}

// Bug: the sweep takes a sync's files no holder settled for the swept holder's own whatever
// sync they name (ownMark, a mark with no code), though the files' first line names their sync
// by its id, the holder's op. A holder now starts before its lock wait, so a reboot leaves a
// record of one that never held the lock beside the one cut in its copy, and both end cut "in
// its copy". The same holds for a mark by its file's time: one the lock's holder wrote while
// this holder waited is newer than this holder's start.
func TestReview1MythosSweepOfAHolderOverAnotherSyncsFiles(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	base := t.TempDir()
	// Another sync's claim of the child, by its id: its holder was cut in its copy.
	write(t, filepath.Join(base, remote.SyncStartedFile), "vm1:prod 1764500000.000001\n", 0o600)
	l := sweptRecord(t, env, host, base, activity.KindSync, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1","parent":"vm1:prod"`)
	if l.At == activity.AtData {
		t.Errorf("a holder cut waiting for the lock, another sync's files (1764500000.000001) on the child: at %q, %q; want %q", l.At, l.Msg, activity.AtBefore)
	}
}

// Bug: a reset whose copy went in whole (its mark cleared) and whose services could not be made
// ends failed, step finish, with no down on its end and no left-down note: childFinish names
// what is left down from the record's stop lines, and a reset's record holds its first line
// alone, its wipe having removed every container. The child is left with the parent's data and
// none of its services, which the log says nowhere (internals/activity.md: services that did
// not start again are noted once found, and the end carries them whatever its result), and the
// settle that makes them later notes them started-again, "left stopped by an operation cut
// off", though the reset ended on its own.
func TestReview1MythosResetWhoseServicesWereNotMadeNotesNoneDown(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_UP=shop-dev"}, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[before:]
	dev := filepath.Join(s.root, "shop", "dev")
	if left := fakeDown(s, "shop-dev"); len(left) == 0 || readMark(dev) != nil {
		t.Fatalf("the reset's copy complete and its services not made is not staged: %q down, its mark %+v\n%s", left, readMark(dev), out)
	}
	end := mythosEnd(ls, activity.KindReset, "shop/dev")
	if end == nil {
		t.Fatalf("no end of the reset:\n%s", out)
	}
	if len(end.Down) == 0 || len(mythosNotes(ls, activity.KindLeftDown, "shop/dev")) == 0 {
		t.Errorf("a reset whose services were not made ends %s (%q) with down %v and %d left-down notes: %v have no container\n%s",
			end.Result, end.Msg, end.Down, len(mythosNotes(ls, activity.KindLeftDown, "shop/dev")), fakeDown(s, "shop-dev"), out)
	}
}

// A holder's start comes before its wait for the child's release lock, so the wait has its end
// whatever comes of it: given up, busy with exit 75; its session gone meanwhile, cancelled by
// its watcher, once, the script's own exit after it writing none; the lock had, the sync's own.
// Its record is there through the wait and gone at its end (its lock is the fake flock's
// here: TestActivitySweep has a held record skipped). The lock is busy only for the holder: a
// sync's first wait for it is the write of what it inherits, which writes no line.
func TestReview1MythosHolderWaitingForTheLock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode, flock string
		want, exit  string
	}{
		{"given up", "1", activity.ResultBusy, "75"},
		{"had", "0", activity.ResultOK, ""},
		{"its session gone", "1", activity.ResultCancelled, ""},
	} {
		t.Run(c.mode, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			// The release lock (fd 9) is free for the first script that asks (the inherit's
			// write) and held for the second, the holder, whose wait takes until waited.go.
			dir := t.TempDir()
			asked, waited := filepath.Join(dir, "asked"), filepath.Join(dir, "waited")
			s.fake("flock", "#!/bin/sh\n"+testfile.Waits+`echo "flock $*" >> "$DOCKER_LOG"
case "$*" in
  '-n 9') echo asked >>`+remote.Quote(asked)+`; [ "$(wc -l <`+remote.Quote(asked)+` | tr -d ' ')" != 2 ] || exit 1 ;;
  '-w 600 9') : >`+remote.Quote(waited)+`; waitFor `+remote.Quote(waited+".go")+` 20; exit `+c.flock+` ;;
esac
exit 0
`)
			dev := filepath.Join(s.root, "shop", "dev")
			before := len(activityLines(t, host))
			cmd, out := s.start(nil, nil, "@dev", "--sync", "--yes")
			waitFile(t, waited, "the holder's wait for the lock", startWait, out.String)
			ends := func() (n int, last activity.Line) {
				for _, l := range activityLines(t, host)[before:] {
					if l.Kind == activity.KindSync && l.Phase == activity.PhaseEnd {
						n, last = n+1, l
					}
				}
				return n, last
			}
			records := 0
			for _, r := range activity.Records(dev) {
				if r.Kind == activity.KindSync && !r.New && !r.Taken {
					records++
				}
			}
			if n, _ := ends(); records != 1 || n != 0 {
				t.Errorf("the holder waiting for the lock: %d records of its own, %d ends; want its record and no end yet\n%s", records, n, out.String())
			}
			if c.want == activity.ResultCancelled {
				// The operator killed outright: the session's end reaches the watcher.
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
					if n, _ := ends(); n > 0 {
						break
					}
					if time.Since(start) > 20*time.Second {
						t.Fatalf("the watcher never ended the holder whose session went:\n%s", out.String())
					}
				}
			}
			write(t, waited+".go", "", 0o644)
			_ = cmd.Wait()
			// The script's exit, its record gone with its end.
			for start := time.Now(); len(activity.Records(dev)) > 0; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 20*time.Second {
					t.Fatalf("the holder's record stayed: %v\n%s", activity.Records(dev), out.String())
				}
			}
			n, end := ends()
			exit := ""
			if end.Exit != nil {
				exit = strconv.Itoa(*end.Exit)
			}
			if n != 1 || end.Result != c.want || exit != c.exit {
				t.Errorf("the holder's ends: %d, the last %s exit %q; want one, %s exit %q\n%s", n, end.Result, exit, c.want, c.exit, out.String())
			}
		})
	}
}
