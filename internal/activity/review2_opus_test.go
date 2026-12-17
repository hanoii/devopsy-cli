package activity

import (
	"path/filepath"
	"testing"
	"time"
)

// Bug (review 2, Opus): a count owed while the log takes no line (414df81) is counted as a line
// not taken (Unwritten) at every retry of its flush, though it stays owed and is written once the
// log takes lines again: five flushes with the log away count five lines for one owed count, and
// --server-setup then says "5 of them lost" (applySetup's end) where nothing was lost. An owed
// count is no line lost; it should count once at most.
func TestReview2OpusOwedCountNotCountedLostAtEachRetry(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for i := range 3 {
		g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Duration(i)*time.Minute))
	}
	// The log away with its directory, so no open waits out a rotation: each flush fails at once.
	away := g
	away.Path = filepath.Join(filepath.Dir(g.Path), "gone", "activity.log")
	for i := range 5 {
		away.flush(h.Add(time.Hour + time.Duration(i)*time.Minute))
	}
	owed := UnwrittenCount(g.Unwritten)
	// The log back: the owed count is written, none of it lost.
	g.flush(h.Add(time.Hour + 10*time.Minute))
	if ls := lines(); len(ls) != 2 || ls[1].Count != 2 {
		t.Fatalf("the control: the log back wrote %+v, want the first line and the hour's count of 2", ls)
	}
	if owed > 1 {
		t.Errorf("one owed count, written once the log took lines again, was counted %d times as a line not taken", owed)
	}
}
