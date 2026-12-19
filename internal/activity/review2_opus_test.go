package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// review2OwedCount leaves who's state at state owing one count of a past hour (2 execs counted
// behind a written one), as TestDoorTurnOwesAnHoursCounts does.
func review2OwedCount(t *testing.T, g Log, state string, who DoorWho) {
	t.Helper()
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
}

// review2Counts is how many count lines the log at path and its rotated files hold.
func review2Counts(t *testing.T, path string) int {
	t.Helper()
	n := 0
	for _, p := range []string{path + ".2", path + ".1", path} {
		for _, l := range logLinesAt(t, p) {
			if l.Count > 0 {
				n++
			}
		}
	}
	return n
}

// review2Ended is g with its turns ended after step, as a door killed there.
func review2Ended(g Log, step string) Log {
	g.test = &turnHooks{endAt: func(s string) bool { return s == step }}
	return g
}

// Review 2 (Opus), a bug: an owed count whose turn's write was cut (a door killed between two
// pages of it, or a short write on a disk the project's own containers filled, whose state's
// put-back then finds no block either), the cut piece the log's last bytes, is taken as paid and
// never written. readLines leaves an unterminated last line unread, so readLog's
// followed[ino] (pos.Offset >= size) is false and settle deletes the count as "no longer
// followed", although the log is the very file the count was marked to. The project's next
// turn comes first wherever nothing else wrote since (a disk just freed): its hour's counts,
// each standing for many lines, are unwritten without a sign left. The fix at the cause:
// readLog's file is followed to its end when what is left past the read holds no newline.
func TestReview2OpusOwedCountCutAtTheLogsEnd(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	review2OwedCount(t, g, state, who)
	if _, err := review2Ended(g, "cut").DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	if n := review2Counts(t, g.Path); n != 1 {
		t.Errorf("the hour's count, its write cut at the log's end: written %d times, want once", n)
	}
}

// Review 2 (Opus), a bug (the gap the builder named, and what keeps it open): a turn ended
// between its state and its write leaves its owed counts marked written to the log's file
// (countEntry.Ino), and only a turn settles them. The sweep never turns such a state: Quiet and
// Empty count only due() (Ino 0), so FlushDoorTurns takes it for quiet. The count then waits for
// the project's own next turn, and two rotations (or 4 MiB of others' lines, readLog's skip)
// before that turn lose it as paid. A sweep that turned the state while its file is still
// followed would settle it at once. The fix at the cause: an owed count marked but not yet
// settled is not quiet (and not empty), so the next sweep settles it.
func TestReview2OpusSweepSettlesACountMarkedButNotWritten(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	review2OwedCount(t, g, state, who)
	if _, err := review2Ended(g, "state").DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	// The sweep, as every devopsy of the deploy user's runs it, the project live.
	g.FlushDoorTurns(root, liveOwners(who), stampTest, "", time.Time{})
	rotate := func() {
		if _, err := os.Stat(g.Path + ".1"); err == nil {
			if err := os.Rename(g.Path+".1", g.Path+".2"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(g.Path, g.Path+".1"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rotate()
	rotate()
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := review2Counts(t, g.Path); n != 1 {
		t.Errorf("the hour's count, its turn ended before its write, a sweep and two rotations after: written %d times, want once", n)
	}
}

// Review 2 (Opus), a bug: a gone user's directory is removed with a debt. A turn ended between
// its state and its write leaves its owed count marked written; the user is then removed (its
// destroy's drop). The sweep finds the directory named by no owner, its state's last owner known,
// but Quiet and Empty both skip a marked count: no turn settles it, and the directory goes with
// the count never written. Same cause as above (Quiet and Empty read only due()).
func TestReview2OpusGoneUsersDirectoryKeptWhileItOwes(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	review2OwedCount(t, g, state, who)
	if _, err := review2Ended(g, "state").DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	g.FlushDoorTurns(root, liveOwners(), stampTest, "", time.Time{})
	n := review2Counts(t, g.Path)
	_, err := os.Stat(filepath.Dir(state))
	if n != 1 && os.IsNotExist(err) {
		t.Errorf("a gone user's directory removed with its count never written (%d count lines)", n)
	}
}

// Review 2 (Opus), a bug: a wait for a project's turn that ran out before the project's first
// turn wrote its state leaves a mark in a directory with no state, and DoorPendingLines shows
// it as a lock-gave-up of no project user (DoorGaveUpLine of an empty Who): --activity's pending
// row reads as the deploy user's own wait. The flush writes the same mark as its owner's
// (TestFlushOfAMarkWithNoState); the pending row should say whose it is too.
func TestReview2OpusPendingMarkWithNoStateNamesItsProject(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "turns")
	markIn(t, filepath.Join(root, "00000000000000aa"))
	ps := DoorPendingLines(root)
	if len(ps) != 1 {
		t.Fatalf("pending: %+v, want the mark's line", ps)
	}
	if l := ps[0].Line; l.As == "" && l.Project == "" {
		t.Errorf("a project's mark with no state shown as no project user's: %+v", l)
	}
}

// Review 2 (Opus), a bug (low): a count written once is written again when the log's file it was
// marked to is removed (gzip removes it after its second rotation, compress and delaycompress)
// and its inode is reused by the log (a later rotation's create), before the project's next
// turn: readLog takes the new log for the file its last read ended in (a Position is its inode
// alone), reads it from the old offset to its end without the line, and settle owes the count
// again. Simulated here by setting the state's inodes to the new log's, as a reuse leaves them.
// A sweep that settled marked counts at once (the test above) narrows the window to the time
// between the write and the next sweep; the cause is a file known by its inode alone.
func TestReview2OpusCountWrittenOnceAcrossAnInodesReuse(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	review2OwedCount(t, g, state, who)
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := review2Counts(t, g.Path); n != 1 {
		t.Fatalf("the count written %d times, want once", n)
	}
	// Rotated away, removed, and the log made anew, longer than where the last read ended,
	// with another project's lines.
	if err := os.Rename(g.Path, g.Path+".2"); err != nil {
		t.Fatal(err)
	}
	other := Log{Path: g.Path, Max: MaxDoorLine}
	if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if !other.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: "devopsy-blog", Project: "00000000000000bb"}) {
			t.Fatal("another project's line")
		}
	}
	f, err := os.Open(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	reused := inoOf(f)
	f.Close()
	st := ReadDoorState(state)
	if fi, _ := os.Stat(g.Path); fi.Size() < st.Read.Offset {
		t.Fatalf("the new log, %d bytes, shorter than the last read's end, %d", fi.Size(), st.Read.Offset)
	}
	st.Read.Ino = reused
	for _, e := range st.Owed {
		e.Ino = reused
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := review2Counts(t, g.Path); n != 1 {
		t.Errorf("the count, its file's inode reused by the log: written %d times, want once", n)
	}
}
