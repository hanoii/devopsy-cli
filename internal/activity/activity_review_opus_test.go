package activity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Review round 1 (Opus), bug: maxRead's comment says a line longer than it is "kept to its
// first bytes", but bufio.Scanner stops with bufio.ErrTooLong instead, so one long line (a
// mistaken `cat file >> activity.log` by the deploy user, which the append-only flag lets
// through) makes ReadSince fail on the live log: --activity then reads nothing at all until
// the next rotation, and a rotated file holding one is listed unread whole.
func TestReviewOpusReadSinceSurvivesALongLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	good := `{"t":"` + Time(time.Now()) + `","kind":"server-setup","phase":"end","result":"ok","msg":"the server's setup applied, nothing to change"}`
	if err := os.WriteFile(log, []byte(good+"\n"+strings.Repeat("x", maxRead+1)+"\n"+good+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	r, err := ReadSince(log, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("a line past maxRead failed the whole read: %v", err)
	}
	if len(r.Entries) != 3 || !r.Entries[0].Parsed || r.Entries[1].Parsed || !r.Entries[2].Parsed {
		t.Errorf("want both lines of devopsy's and the long one kept to its first bytes, got %d entries", len(r.Entries))
	}
}
