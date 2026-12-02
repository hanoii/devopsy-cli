package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Bug (review round 2): the writer waits out one of the two states a rotation shows it, the
// log gone (logrotate's rename before its create), and not the other, the new log there and
// not yet the deploy user's: logrotate creates it root's, mode 0600, then gives it to the
// owner and mode its `create` names, and an open in between fails on permission, which Append
// takes at once for a line the log does not take. Counted on Ubuntu 26.04 (logrotate 3.22.0,
// devopsy's rotation, a loop of the writer's own open through 300 rotations): 1854 opens met
// the log gone, 369 one not theirs yet, so about one line in six that meets a rotation is
// lost and leaves W0016 until the next line.
//
// Not parallel: it checks a wait of 100 ms (reopenWait), the log made the writer's a tenth
// into it.
func TestAppendWaitsForALogNotYetTheWriters(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	// The new log as logrotate's create leaves it for a moment: there, and no one's to open.
	if err := os.WriteFile(g.Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(g.Path, 0); err != nil {
		t.Fatal(err)
	}
	given := make(chan error, 1)
	timer := time.AfterFunc(reopenWait/10, func() { given <- os.Chmod(g.Path, 0o640) })
	defer timer.Stop()
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	if err := <-given; err != nil {
		t.Fatal(err)
	}
	r, err := ReadSince(g.Path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if n := UnwrittenCount(g.Unwritten); len(r.Entries) != 1 || n != 0 {
		t.Errorf("a line written while the new log was not yet the writer's: %d in the log, %d counted as not taken", len(r.Entries), n)
	}
}
