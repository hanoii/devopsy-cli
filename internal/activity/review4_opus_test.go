package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Review 4 (Opus) of feat/activity-project-reads.

// A turn that took a mark and ended before its line was written (its door ended past the state's
// write, as an ask's end does anywhere in a turn) leaves the taken mark, its waits owed a line; a
// wait that runs out meanwhile leaves a mark beside it, each a row of a read's look
// (DoorPendingOf). Once the turns that follow took every mark, each row of that look is paid by
// a line, none shown as a line still to come that never comes, and the line standing for the
// first wait carries its time (docs/activity.md: a lock-gave-up's last "is the time the first of
// those waits ran out").
//
// BUG (review 4, Opus): DoorTurn renames the new mark onto the taken one (os.Rename replaces it),
// so the first mark's file and time are gone: one line is written, its last the second wait's,
// and the first mark's row is paid by no line, ever.
func TestReview4ATakenMarksWaitsKeepTheirRow(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	// The first wait that ran out, two minutes ago.
	first := time.Now().Add(-2 * time.Minute)
	markIn(t, dir)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), first, first); err != nil {
		t.Fatal(err)
	}
	// A turn takes it and ends past its state's write, before the log's: no line written.
	g.test = &turnHooks{noSync: true, endAt: func(step string) bool { return step == "state" }}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, DoorGaveUpTaken)); err != nil {
		t.Fatalf("the turn ended before its line left no taken mark: %v", err)
	}
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindLockGaveUp {
			t.Fatalf("the turn ended before its write wrote %+v", l)
		}
	}
	// A second wait runs out a minute ago: its mark beside the taken one. A read looks.
	second := time.Now().Add(-time.Minute)
	markIn(t, dir)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), second, second); err != nil {
		t.Fatal(err)
	}
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
	if n, at := gaveUpShown(look, nil); n != 2 {
		t.Fatalf("the read's look: %d rows (%v), want the two marks'", n, at)
	}
	// The turns that follow, as the read's scan goes on, until no mark is left.
	g.test = &turnHooks{noSync: true}
	for i := 0; i < 3 && hasMark(dir); i++ {
		if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	if hasMark(dir) {
		t.Fatal("three turns left a mark")
	}
	rows, lines := readAsTheDoor(t, g.Path, who.Project, look)
	if len(rows) != 0 {
		_, at := gaveUpShown(rows, lines)
		t.Errorf("rows of the look no line pays once the turns took every mark: %+v (shown: %v)", rows, at)
	}
	firstAt := false
	for _, l := range lines {
		if l.Kind == KindLockGaveUp && l.Last == Time(first) {
			firstAt = true
		}
	}
	if !firstAt {
		t.Errorf("no lock-gave-up carries the first wait's time %s as its last: %+v", Time(first), lines)
	}
}
