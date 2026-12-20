package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A line a turn wrote before a wait gave up pays no row of that wait's mark: the mark is made
// while the turn holds the lock, after the turn took what there was to take, so its own
// lock-gave-up comes with a later turn, and until then a read's look shows it as a row.
//
// Bug (review round 3, the paying rule): pays tells a mark's own line from the lock-gave-up
// lines written before the mark by their times alone, the line's the clock its turn read first
// and the mark's its file's, both cut to the log's millisecond, and looks at nothing else of the
// line (its lock, whether it is a claim). A mark made in the millisecond of a turn's clock, after
// that turn's take, is paid by the line the turn wrote for the mark it took, or by a claimed wait
// on another lock that the turn wrote with no op (a caller that hands the door none): the wait
// that gave up is then in no row and no line of any read until the project's next turn. The
// first case below is the control, the same order a second apart, which the rule gets right, and
// which a fix of the rule's other side (a turn's clock read before the mark it takes was made)
// must keep.
func TestReview3MythosALineWrittenBeforeAMarkNeverPaysIt(t *testing.T) {
	t.Parallel()
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	owners := func(string) (DoorOwner, bool) {
		return DoorOwner{Who: who, Caps: DoorCapsOf(0), Level: "shop/"}, true
	}
	for _, c := range []struct {
		name string
		// later is how long after the turn's clock the wait gave up.
		later time.Duration
		// claim: the turn's line is a claimed wait on the images lock, with no mark to take.
		claim bool
	}{
		{"the line of a mark the turn took, the wait a second after its clock", time.Second, false},
		{"the line of a mark the turn took, the wait in its clock's millisecond", 400 * time.Microsecond, false},
		{"a claimed wait on the images lock, the wait in its clock's millisecond", 400 * time.Microsecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, state := doorTestLog(t)
			dir := filepath.Dir(state)
			// The turn's clock, a fifth into its millisecond.
			clock := time.Now().Truncate(time.Millisecond).Add(200 * time.Microsecond)
			var own *Line
			if c.claim {
				l, err := Claimed(Line{Kind: KindLockGaveUp, Phase: PhaseNote, Lock: LockImages, Env: "shop/prod"}, "shop")
				if err != nil {
					t.Fatal(err)
				}
				l = DoorClaim(l, who, "deploy", "")
				own = &l
			} else {
				// An earlier wait's mark, which the turn takes and writes.
				markIn(t, dir)
				if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), clock.Add(-5*time.Second), clock.Add(-5*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true, endAt: func(step string) bool {
				if step != "state" {
					return false
				}
				// Past its take, the turn still holding the lock: another request's wait for it
				// runs out and leaves its mark, as doorLines.take does.
				mark := filepath.Join(dir, DoorGaveUp)
				f, err := os.OpenFile(mark, os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Error(err)
					return false
				}
				f.Close()
				if err := os.Chtimes(mark, clock.Add(c.later), clock.Add(c.later)); err != nil {
					t.Error(err)
				}
				return false
			}}
			gaveUp := DoorGaveUpLine(who)
			gaveUp.Env = "shop/"
			if _, err := g.DoorTurn(state, who, DoorCapsOf(0), own, gaveUp, DoorFlushMax, func() {}); err != nil {
				t.Fatal(err)
			}
			// What the turn wrote: the one lock-gave-up, its own or its mark's.
			read, err := ReadSince(g.Path, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if len(read.Entries) != 1 || read.Entries[0].Line.Kind != KindLockGaveUp || read.Entries[0].Line.Claim != c.claim {
				t.Fatalf("the turn wrote %+v, want its one lock-gave-up", read.Entries)
			}
			if _, err := os.Lstat(filepath.Join(dir, DoorGaveUp)); err != nil {
				t.Fatalf("the later wait's mark is not there for the next turn: %v", err)
			}
			// A read's one look, after the turn: the later wait's mark, its line not written yet.
			look := DoorPendingOf(filepath.Dir(dir), filepath.Base(dir), owners, nil, time.Time{})
			if len(look) != 1 || look[0].Line.Kind != KindLockGaveUp || look[0].Line.Lock != LockActivity {
				t.Fatalf("the look gave %+v, want the mark's one row", look)
			}
			if left := Unpaid(look, read.Entries); len(left) != 1 {
				t.Errorf("the line written before the wait gave up (t %s, lock %s, claim %v) paid the row of its mark (t %s): the wait is shown as no row and no line",
					read.Entries[0].Line.T, read.Entries[0].Line.Lock, read.Entries[0].Line.Claim, look[0].Line.T)
			}
		})
	}
}
