package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Review round 1 (Opus) of the door's activity: tests that prove a bug, kept failing until
// it is fixed, each naming it.

// Bug (review 1, Opus): a mark the flush writes (FlushDoorTurns, run by the deploy user's
// sweeps, --gc and a destroy) comes out as a not-written line ("lines past their cap not
// written: lock-gave-up") and never as the lock-gave-up docs/activity.md promises, since the
// flush's turn places the mark's line against DoorCaps{}, whose cap of 0 every line is over.
// A gone user's mark has no other writer.
func TestReviewOpusFlushWritesTheMarksLockGaveUp(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := filepath.Join(root, who.Project, "state")
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		doorTurns(t, g, state, who, DoorCapsOf(0), up)
		// A wait for the project's turn that ran out since.
		if err := os.WriteFile(filepath.Join(root, who.Project, DoorGaveUp), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		g.FlushDoorTurns(root, func(string) bool { return live }, "", time.Time{})
		ls := logLinesAt(t, g.Path)
		if last := ls[len(ls)-1]; len(ls) != 2 || last.Kind != KindLockGaveUp || last.Lock != LockActivity || last.As != who.As || last.Project != who.Project {
			t.Errorf("live %v: the flush wrote %d lines, the last a %s (capped %q, lock %q), want the mark's lock-gave-up on the project's activity lock",
				live, len(ls)-1, last.Kind, last.Capped, last.Lock)
		}
		if hasMark(filepath.Join(root, who.Project)) {
			t.Errorf("live %v: the mark kept after the flush wrote its line", live)
		}
	}
}

// Bug (review 1, Opus): one project's state that cannot be written refuses its starts with
// W0016 (lineUnwritten) for as long as it lasts, but the count --server-info warns by is the
// log's, removed by the next line any other project or the deploy user gets into the log: the
// admin is told the log takes lines again while that project's starts are still refused. On a
// server whose server.yaml (and so door/activity and the count) is on a full disk and the log
// on another, the count cannot even grow. The state's failure is a condition of its own, not
// the log's lines.
func TestReviewOpusUnwrittenKeptWhileAStateFails(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	shop := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	blog := DoorWho{As: "devopsy-blog", Project: "00000000000000bb"}
	line := func(who DoorWho, env string) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: env, Verb: "up", As: who.As, Project: who.Project}
	}
	shopDir := filepath.Join(root, shop.Project)
	if err := os.MkdirAll(shopDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// shop's state alone cannot be written.
	if err := os.Chmod(shopDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shopDir, 0o700) })
	turn := func(who DoorWho, l Line) error {
		_, err := g.DoorTurn(filepath.Join(root, who.Project, "state"), who, DoorCapsOf(0), &l, DoorGaveUpLine(who), DoorFlushMax, func() {})
		return err
	}
	if err := turn(shop, line(shop, "shop/prod")); err == nil {
		t.Fatal("shop's turn went with its state unwritable")
	}
	if UnwrittenCount(g.Unwritten) == 0 {
		t.Fatal("shop's line not counted unwritten")
	}
	// Another project's line goes through, shop's state still unwritable.
	if err := turn(blog, line(blog, "blog/prod")); err != nil {
		t.Fatal(err)
	}
	if err := turn(shop, line(shop, "shop/prod")); err == nil {
		t.Fatal("shop's turn went with its state still unwritable")
	}
	if err := turn(blog, line(blog, "blog/prod")); err != nil {
		t.Fatal(err)
	}
	if UnwrittenCount(g.Unwritten) == 0 {
		t.Error("W0016's count gone while shop's state still cannot be written and its starts are refused")
	}
}

// Bug (review 1, Opus): compose's kill is a stop by its verb alone (doorGates), so a line not
// taken lets `kill -s <signal>` through unseen, which does not stop: SIGHUP has a server
// reload the config the project wrote, SIGCONT resumes what was paused. A kill with -s is no
// stop the door can tell; a plain kill (SIGKILL) and rm -s stay stops.
func TestReviewOpusKillWithASignalIsNoStop(t *testing.T) {
	t.Parallel()
	kill := Line{Kind: KindCompose, Verb: "kill", Flags: []string{"-s"}}
	if DoorGateOf(kill) == DoorStops {
		t.Error("compose kill -s <signal> gated as a stop: let through unseen when its line is not taken")
	}
	for _, l := range []Line{{Kind: KindCompose, Verb: "kill"}, {Kind: KindCompose, Verb: "rm", Flags: []string{"-s"}}} {
		if DoorGateOf(l) != DoorStops {
			t.Errorf("compose %s %v is no stop", l.Verb, l.Flags)
		}
	}
}

// Bug (review 1, Opus): a count a turn wrote stays owed until a later read finds it; a read
// that finds the log rotated twice since (its file neither the log nor .1) finds none of it,
// and the count's line is written again: a project idle across two rotations, with no flush
// in between (no deploy user's command, no --gc), doubles every count it wrote last.
func TestReviewOpusOwedNotWrittenTwiceAcrossRotations(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	// The hour over: the state as a past hour's.
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	// The next turn writes the count.
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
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
	counts := 0
	for _, p := range []string{g.Path + ".2", g.Path + ".1", g.Path} {
		for _, l := range logLinesAt(t, p) {
			if l.Count > 0 {
				counts++
			}
		}
	}
	if counts != 1 {
		t.Errorf("the hour's count written %d times across two rotations, want once", counts)
	}
}

// Bug (review 1, Opus), the cause of an owed count written twice: a state keeps a count it wrote
// as owed until a read finds its line, and --activity's pending rows (DoorPendingLines) leave
// one out only where the window read holds that line, so a count written before the window (a
// day by default) shows as due, a line not yet written, until the project's next turn or a flush.
func TestReviewOpusWrittenCountNotPending(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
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
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	// Its line is in the log, older than what the view read.
	if ps := DoorPendingLines(root, nil); len(ps) != 0 {
		t.Errorf("a count the log holds shown as %s, not yet written: %+v", ps[0].State, ps[0].Line)
	}
}
