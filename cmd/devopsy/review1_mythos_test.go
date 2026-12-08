package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"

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
