package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// review3ReadAsTheDoor reads what a project user's read shows of the project whose id is id, as
// the door's activityRead does: look, its one look at the project's state, taken before; the
// scan of the log at path, each line of the project's paying a row of look (Pays), and the rows
// left (Unpaid). It is the rows shown and the lines shown.
func review3ReadAsTheDoor(t *testing.T, path, id string, look []Pending) ([]Pending, []Line) {
	t.Helper()
	var paid []Entry
	var lines []Line
	_, err := Scan(path, time.Now().Add(-24*time.Hour), 1<<20, time.Now().Add(time.Minute), func(e Entry) (string, bool) {
		if !e.Parsed || e.Open != "" || e.Pending != "" || e.Line.Project != id {
			return "", false
		}
		if Pays(look, e.Line) {
			paid = append(paid, e)
		}
		lines = append(lines, e.Line)
		return e.Raw, true
	})
	if err != nil {
		t.Fatal(err)
	}
	return Unpaid(look, paid), lines
}

// review3GaveUp counts the waits given up on the project's turn a read shows, its rows of a mark
// and its lock-gave-up lines, and gives their times.
func review3GaveUp(rows []Pending, lines []Line) (int, []string) {
	var at []string
	for _, p := range rows {
		if p.Line.Kind == KindLockGaveUp {
			at = append(at, "row "+p.Line.T)
		}
	}
	for _, l := range lines {
		if l.Kind == KindLockGaveUp {
			at = append(at, "line "+l.T)
		}
	}
	return len(at), at
}

// Review round 3 (Opus), a failing test that proves a bug: a mark made after a turn read its
// clock and before it took the mark (a wait for the project's turn that ran out while the turn
// read the log, up to 4 MiB of it) is taken by that turn, whose lock-gave-up line has the turn's
// clock, older than the mark. A read that looked at the mark before the turn wrote its line then
// finds that line too old to pay the mark's row (pays: no earlier than the mark), and shows the
// one wait twice, as the row and as the line.
func TestReview3OpusAMarkTakenAfterItsTurnsClockIsShownOnce(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	// The project's state and directory, by a first fact.
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, gaveUp, DoorFlushMax, func() {}); err != nil {
		t.Fatal(err)
	}
	var look []Pending
	g.test = &turnHooks{noSync: true, clock: func() time.Time {
		// The turn's clock, read as the turn begins; its read of the log takes it a second.
		at := time.Now().Add(-time.Second)
		// Meanwhile another door's wait for the project's turn runs out, leaving the mark as
		// doorLines.take does, and a read looks at the project's state.
		markIn(t, dir)
		look = DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
		return at
	}}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if hasMark(dir) {
		t.Fatal("the turn left the mark: it did not take it")
	}
	if n, _ := review3GaveUp(look, nil); n != 1 {
		t.Fatalf("the read's look: %+v, want the mark's row", look)
	}
	rows, lines := review3ReadAsTheDoor(t, g.Path, who.Project, look)
	if n, at := review3GaveUp(rows, lines); n != 1 {
		t.Errorf("one wait given up, shown %d times: %v", n, at)
	}
}

// Review round 3 (Opus), a failing test that proves a bug: the look gives one row for a project's
// marks, the oldest's (markOf), and a line no older than that row pays it. A turn that took a
// mark and wrote its line, then ended before removing it (a door ended there, or a read looking
// in the moment before the removal), leaves the taken mark beside a mark made since by another
// wait that ran out, whose line no turn wrote yet: the taken mark's line pays the one row, and
// the later wait is shown nowhere, though the log holds its own line once the next turn runs.
func TestReview3OpusATakenMarksLineLeavesALaterMarkShown(t *testing.T) {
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
	markIn(t, dir)
	first := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), first, first); err != nil {
		t.Fatal(err)
	}
	// A turn a minute ago takes it and writes its line, then ends before removing it.
	at := time.Now().Add(-time.Minute)
	g.test = &turnHooks{noSync: true, clock: func() time.Time { return at }, endAt: func(step string) bool { return step == "written" }}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, DoorGaveUpTaken)); err != nil {
		t.Fatalf("the turn ended past its write left no taken mark: %v", err)
	}
	// A second wait runs out now: its mark, its line not written.
	markIn(t, dir)
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
	rows, lines := review3ReadAsTheDoor(t, g.Path, who.Project, look)
	shown, times := review3GaveUp(rows, lines)
	// The next turn writes the second wait's line: the log's own count of the waits.
	g.test = &turnHooks{noSync: true}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	written := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindLockGaveUp {
			written++
		}
	}
	if written != 2 {
		t.Fatalf("the log holds %d lock-gave-up lines once the next turn ran, want the two waits'", written)
	}
	if shown != written {
		t.Errorf("two waits given up, the read showed %d: %v", shown, times)
	}
}

// Review round 3 (Opus), a failing test that proves a bug: a mark's line goes through its turn's
// fates like any fact (place), so past its kind's cap on its level it is written as a not-written
// line in its place (FateOver), which stands for it. A read that looked at the mark before that
// turn finds no lock-gave-up line to pay the mark's row (pays: the mark's row only by a
// lock-gave-up line), and shows the one wait twice: as the row, and as the not-written line
// written in its line's place.
func TestReview3OpusAMarksLinePastItsCapPaysItsRow(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	caps := DoorCaps{Total: 100, Cap: 1, Keys: 10}
	// One hour for the two turns and the second mark between them, whenever the test runs.
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	turnAt := func(at time.Time) {
		t.Helper()
		g.test = &turnHooks{noSync: true, clock: func() time.Time { return at }}
		if _, err := g.DoorTurn(state, who, caps, nil, gaveUp, 0, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	// A first wait that ran out, its line written: the cap of its kind on its level reached.
	markIn(t, dir)
	turnAt(hour.Add(10 * time.Minute))
	// A second wait runs out, and a read looks at the project's state.
	markIn(t, dir)
	second := hour.Add(15 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), second, second); err != nil {
		t.Fatal(err)
	}
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-24*time.Hour))
	// The next turn takes it: its line past the cap, a not-written line written in its place.
	turnAt(hour.Add(20 * time.Minute))
	rows, lines := review3ReadAsTheDoor(t, g.Path, who.Project, look)
	n, times := review3GaveUp(rows, lines)
	over := 0
	for _, l := range lines {
		if l.Kind == KindNotWritten && l.Capped == KindLockGaveUp {
			over++
		}
	}
	if over != 1 {
		t.Fatalf("the second mark's line: %d not-written lines in its place, want 1: %+v", over, lines)
	}
	if n+over != 2 {
		t.Errorf("two waits given up, the read showed %d (%v, and %d not-written line)", n+over, times, over)
	}
}
