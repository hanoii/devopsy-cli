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
