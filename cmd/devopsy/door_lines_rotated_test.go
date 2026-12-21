package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 1 of refactor/activity-door-facts, a bug: a line whose turn rotated its
// project's file (activity.ErrRotated) is written to the new file only while the request's
// bound has time left, since take reads the deadline before it turns again. Past it the line
// is said not written (W0016, with nothing counted) though the rotation left an empty file
// to take it: a start is refused, a stop goes on with no line, and the project is left with
// its rotated file alone, which --activity does not read
// (TestReadAllReadsARotatedFileWithoutItsLiveOne). A rotation is the turn's own work, never a
// wait: its line goes to the new file whatever is left of the bound, which still bounds the
// wait for that file's lock.
//
// The bound with none left is a request's whose shared bound ran out before its line, which
// leaves the line a millisecond (sharedBound.within); the file's lines are ones cut short,
// which reading back takes the turn past that millisecond. The control, a bound with time
// left, writes the line.
func TestDoorWritesTheLineThatRotatedItsFile(t *testing.T) {
	t.Parallel()
	for _, left := range []string{"time left", "none left"} {
		t.Run(left, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "shop.log")
			old := strings.Repeat(`{"t":"x`+"\n", 16<<10)
			write(t, file, old, 0o600)
			bound := newSharedBound(time.Minute)
			if left == "none left" {
				bound = newSharedBound(-time.Second)
			}
			w := newDoorLines(activity.Log{Path: file}, activity.Project{Path: file, Lines: 1024, MaxSize: 1}, "devopsy-shop", "shop", testProjectID, testOp, "up", bound)
			w.say = report.New(io.Discard, false, 0)
			l := w.line(activity.KindCompose)
			l.Verb = "up"
			if _, err := w.fact(l); err != nil {
				t.Fatalf("a line whose turn rotated its file: %v, the file left %q, want it written to the new file", err, readString(file))
			}
			if ls := activityLinesAt(t, file); len(ls) != 1 || ls[0].Verb != "up" {
				t.Errorf("the new file's lines: %+v, want the one line", ls)
			}
			if readString(file+".1") != old {
				t.Errorf("the rotated file does not hold the lines before the rotation")
			}
		})
	}
}
