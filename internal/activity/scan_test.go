package activity

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Scan keeps the newest of what it takes, the newest file first, within its budget: the file the
// budget fills gives its newest and is the last read, a file the deadline cuts gives none, a
// rotated file that cannot be read stops it, each cut said by its cause, and a file older than the age is not read; every
// line kept is newer than one point, never a line on both sides of a gap. A rotation meanwhile
// moves names, never the files held.
func TestScanKeepsTheNewestWithNoGap(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	line := func(day int, op string) string {
		b, err := Encode(Line{T: Time(base.AddDate(0, 0, day)), Op: op, Kind: KindUpload, Phase: PhaseNote}, base, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	setup := func(t *testing.T, gzipped bool) string {
		path := filepath.Join(t.TempDir(), "activity.log")
		older := line(1, "1.a") + line(1, "1.b")
		if gzipped {
			var gz bytes.Buffer
			z := gzip.NewWriter(&gz)
			z.Write([]byte(older))
			z.Close()
			older = gz.String()
		}
		for _, f := range []struct {
			name, text string
			day        int
		}{
			{path + ".3", line(0, "0.old"), 0},
			{path + map[bool]string{true: ".2.gz", false: ".2"}[gzipped], older, 1},
			{path + ".1", line(2, "2.a") + line(2, "2.b") + line(2, "2.c"), 2},
			{path, line(3, "3.a") + line(3, "3.b") + `{"t":"being written`, 3},
		} {
			if err := testfile.Write(f.name, []byte(f.text), 0o640); err != nil {
				t.Fatal(err)
			}
			day := base.AddDate(0, 0, f.day)
			if err := os.Chtimes(f.name, day, day); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	// Each op kept is 3 bytes and its newline.
	ops := func(lines []string) string { return strings.Join(lines, " ") }
	op := func(e Entry) (string, bool) { return e.Line.Op, e.Parsed }
	never := base.AddDate(1, 0, 0)
	far := time.Now().Add(time.Hour)
	for _, c := range []struct {
		why      string
		since    time.Time
		budget   int
		deadline func(int) bool // whether the deadline passed at the n-th look at the clock
		keep     func(Entry) (string, bool)
		want     string
		cut      Cut
	}{
		{"all of it back to the age", base.AddDate(0, 0, 1), 1 << 20, nil, op, "1.a 1.b 2.a 2.b 2.c 3.a 3.b", Whole},
		{"a file older than the age not read", base.AddDate(0, 0, 2), 1 << 20, nil, op, "2.a 2.b 2.c 3.a 3.b", Whole},
		{"the budget filled in .1: its newest, nothing older", base, 4 * 4, nil, op, "2.b 2.c 3.a 3.b", CutBudget},
		{"the budget filled at the live log's end", base, 4, nil, op, "3.b", CutBudget},
		{"the deadline in .1: the live log's alone", base, 1 << 20, func(n int) bool { return n > 4 }, op, "3.a 3.b", CutDeadline},
		{"what keep leaves out spends nothing", base.AddDate(0, 0, 1), 3 * 4, nil, func(e Entry) (string, bool) { return e.Line.Op, strings.HasSuffix(e.Line.Op, ".b") }, "1.b 2.b 3.b", Whole},
	} {
		for _, gz := range []bool{false, true} {
			path := setup(t, gz)
			n := 0
			now := func() time.Time {
				n++
				if c.deadline != nil && c.deadline(n) {
					return never
				}
				return time.Now()
			}
			s, err := scan(path, c.since, c.budget, far, c.keep, nil, now)
			if err != nil || ops(s.Lines) != c.want || s.Cut != c.cut {
				t.Errorf("%s (gzip %v): kept %q cut %v (%v), want %q cut %v", c.why, gz, ops(s.Lines), s.Cut, err, c.want, c.cut)
			}
		}
	}
	// The deadline in the live log: nothing kept, the newest lines cut (Live).
	if s, err := scan(setup(t, false), base, 1<<20, far, op, nil, func() time.Time { return never }); err != nil || len(s.Lines) != 0 || s.Cut != CutDeadline || !s.Live {
		t.Errorf("the deadline in the live log: kept %q cut %v live %v (%v)", ops(s.Lines), s.Cut, s.Live, err)
	}
	// A rotated file that cannot be read within the age stops the scan there: what is older
	// would be on the far side of a gap.
	path := setup(t, false)
	if err := os.Chmod(path+".1", 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path + ".1"); err == nil {
		f.Close()
		t.Log("root reads a file of mode 0: the unread file's case is not checked")
	} else if s, err := Scan(path, base, 1<<20, far, op); err != nil || ops(s.Lines) != "3.a 3.b" || s.Cut != CutUnread || s.Unread != path+".1" {
		t.Errorf("an unread .1: kept %q cut %v %q (%v)", ops(s.Lines), s.Cut, s.Unread, err)
	}
	// A directory its reader enters and cannot list hides its rotated files: a gap, never a log
	// with none (a glob would take it for one).
	path = setup(t, false)
	if err := os.Chmod(filepath.Dir(path), 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0o755) })
	if _, err := os.ReadDir(filepath.Dir(path)); err == nil {
		t.Log("root lists a directory of any mode: the unlisted directory's case is not checked")
	} else if s, err := Scan(path, base, 1<<20, far, op); err != nil || ops(s.Lines) != "3.a 3.b" || s.Cut != CutUnread || s.Unread != filepath.Dir(path) {
		t.Errorf("a directory not listed: kept %q cut %v %q (%v)", ops(s.Lines), s.Cut, s.Unread, err)
	} else if r, err := ReadSince(path, base); err != nil || r.Unlisted != filepath.Dir(path) || len(r.Unread) != 0 {
		t.Errorf("a directory not listed, the admin's read: unlisted %q, unread %q (%v)", r.Unlisted, r.Unread, err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// A rotation between the files' listing and their opens: the files held again, each line
	// read once.
	path = setup(t, false)
	rotated := 0
	s, err := scan(path, base.AddDate(0, 0, 1), 1<<20, far, op, func() {
		if rotated++; rotated > 1 {
			return
		}
		for _, mv := range [][2]string{{path + ".3", path + ".4"}, {path + ".2", path + ".3"}, {path + ".1", path + ".2"}, {path, path + ".1"}} {
			if err := os.Rename(mv[0], mv[1]); err != nil {
				t.Fatal(err)
			}
		}
		if err := testfile.Write(path, []byte(line(4, "4.new")), 0o640); err != nil {
			t.Fatal(err)
		}
	}, time.Now)
	if err != nil || ops(s.Lines) != "1.a 1.b 2.a 2.b 2.c 3.a 3.b 4.new" || s.Cut != Whole {
		t.Errorf("through a rotation: kept %q cut %v (%v)", ops(s.Lines), s.Cut, err)
	}
	if _, err := Scan(filepath.Join(t.TempDir(), "none.log"), base, 1, far, op); !os.IsNotExist(err) {
		t.Errorf("no log: %v", err)
	}
}
