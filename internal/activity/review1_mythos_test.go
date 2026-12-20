package activity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review 1, the Mythos reviewer's tests of the scan behind a project user's read of the
// activity log. Each test that fails names the bug it proves.

// A log in a directory its reader may enter and not list is no log with no rotated files: its
// scan says that older lines were left out, or fails, and never gives the live log's lines as
// all there is.
//
// BUG (review 1, Mythos): rotatedFiles lists the rotated files through filepath.Glob, which
// drops the error of a directory it cannot read, so such a directory (its group or mode not
// the reader's, a door whose groups are not the deploy user's) reads as one that holds the
// live log alone: Scan gives the live log's lines with Short unset, and the door then says
// nothing of the rotated files' lines it left out. ReadSince, the admin's read, lists the same
// way and names no file unread either.
func TestReview1MythosADirectoryNotListedIsNoLogWithNoRotatedFiles(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "activity.log")
	now := time.Now()
	for name, op := range map[string]string{path + ".1": "1.rotated", path: "2.live"} {
		b, err := Encode(Line{T: Time(now), Op: op, Kind: KindUpload, Phase: PhaseNote}, now, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		if err := testfile.Write(name, b, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// Entered and not listed, as a directory whose group is not one of the reader's.
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Log("root lists a directory of any mode: the case is not checked")
		return
	}
	s, err := Scan(path, now.Add(-time.Hour), 1<<20, now.Add(time.Hour), func(e Entry) (string, bool) { return e.Line.Op, e.Parsed })
	if err == nil && !s.Short {
		t.Errorf("a directory not listed: kept %q as all there is, the rotated file's line left out with no word", strings.Join(s.Lines, " "))
	}
}
