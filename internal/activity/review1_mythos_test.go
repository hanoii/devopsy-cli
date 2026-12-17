package activity

import (
	"os"
	"testing"
	"time"
)

// Review round 1 (Mythos), bug: a count is dropped though the log did not take its line.
// flushPast appends the past hours' count lines and deletes their entries whatever Append did,
// which returns nothing: with the log not taking lines for that one call (a rotation that
// outlasts openPast's wait, a disk full for a moment), an hour's counts are gone for good, each
// standing for every run past its key's first, where a line in full loses one run. The
// Unwritten file counts one line for all of them, and the next line the log takes removes it.
func TestReview1FlushKeepsACountTheLogDidNotTake(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for i := range 5 {
		g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Duration(i)*time.Minute))
	}
	if got := len(lines()); got != 1 {
		t.Fatalf("five execs in an hour wrote %d lines, want the first alone", got)
	}
	// The log away for one flush, as in a rotation: its count's line is not taken.
	away := g.Path + ".1"
	if err := os.Rename(g.Path, away); err != nil {
		t.Fatal(err)
	}
	g.flush(h.Add(time.Hour + time.Minute))
	if err := os.Rename(away, g.Path); err != nil {
		t.Fatal(err)
	}
	// The log back: the count is still owed, and the next flush writes it.
	g.flush(h.Add(time.Hour + 2*time.Minute))
	ls := lines()
	if len(ls) != 2 || ls[1].Count != 4 || ls[1].Service != "web" {
		t.Errorf("after a flush the log did not take, then one it took: %+v\nwant the first line and its count of 4", ls)
	}
}
