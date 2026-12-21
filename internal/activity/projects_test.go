package activity

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// projectAt is a project's file in a test's directory, on the clock at.
func projectAt(t *testing.T, lines int, at *time.Time) Project {
	t.Helper()
	dir := t.TempDir()
	return Project{Path: filepath.Join(dir, "aa.log"), Lines: lines, Unwritten: filepath.Join(dir, "unwritten"), clock: func() time.Time { return *at }}
}

// turn writes l through p, its file opened as the door opens it.
func turn(t *testing.T, p Project, l Line) Fate {
	t.Helper()
	f, err := os.OpenFile(p.Path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fate, err := p.Turn(f, l)
	if err != nil {
		t.Fatalf("%s %s: %v", l.Kind, l.Verb, err)
	}
	return fate
}

// fileLines are the lines of the file at path alone, parsed, a line that does not parse left
// out.
func fileLines(t *testing.T, path string) []Line {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ls []Line
	for _, raw := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if e := Parse(raw); e.Parsed {
			ls = append(ls, e.Line)
		}
	}
	return ls
}

func composeLine(verb string) Line {
	return Line{As: "devopsy-shop", Project: "00000000000000aa", Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: verb, User: "devopsy"}
}

// A project's file takes its lines of a clock hour up to its count, a counted kind's line once
// per key, the hour's not-written lines aside; past them, one not-written line per kind and verb
// in their place, on the project's level; the next hour takes lines again. A line taken removes
// the server's count of lines not taken.
func TestAProjectsFileTakesItsHoursLines(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	p := projectAt(t, 3, &at)
	if err := os.WriteFile(p.Unwritten, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		verb string
		want Fate
	}{
		{"up", Wrote}, {"exec", Wrote}, {"exec", Held}, {"stop", Wrote},
		{"up", Capped}, {"up", CappedHeld}, {"exec", Held}, {"down", Capped},
	} {
		at = at.Add(time.Minute)
		if got := turn(t, p, composeLine(c.verb)); got != c.want {
			t.Errorf("%s at %s: %d, want %d", c.verb, at.Format(time.TimeOnly), got, c.want)
		}
	}
	if _, err := os.Stat(p.Unwritten); !os.IsNotExist(err) {
		t.Errorf("the server's count of lines not taken kept past a line taken: %v", err)
	}
	at = at.Add(time.Hour)
	if got := turn(t, p, composeLine("up")); got != Wrote {
		t.Errorf("the next hour's first line: %d, want written", got)
	}
	var got []string
	for _, l := range fileLines(t, p.Path) {
		got = append(got, l.Kind+" "+l.Capped+" "+l.Verb+" "+l.Env)
	}
	want := []string{"compose  up shop/prod", "compose  exec shop/prod", "compose  stop shop/prod",
		"not-written compose up shop/", "not-written compose down shop/", "compose  up shop/prod"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the file's lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A file whose last line has no newline (a write cut short) gets one before the next line, so
// the cut line never joins it; a file past its size is renamed at its hour's first line, the
// door then taking the new file, and kept as it is within an hour that has lines.
func TestAProjectsFileAfterACutAndPastItsSize(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	p := projectAt(t, 10, &at)
	const cut = `{"t":"2026-12-01T13:00:00.000Z","kind":"comp`
	if err := os.WriteFile(p.Path, []byte(cut), 0o600); err != nil {
		t.Fatal(err)
	}
	turn(t, p, composeLine("up"))
	if b, _ := os.ReadFile(p.Path); !strings.HasPrefix(string(b), cut+"\n{") || len(fileLines(t, p.Path)) != 1 {
		t.Errorf("after a cut line:\n%s", b)
	}
	p.MaxSize = 1
	at = at.Add(time.Minute)
	if got := turn(t, p, composeLine("stop")); got != Wrote {
		t.Errorf("within an hour with lines past its size: %d", got)
	}
	at = at.Add(time.Hour)
	f, err := os.OpenFile(p.Path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Turn(f, composeLine("down"))
	f.Close()
	if err != ErrRotated {
		t.Fatalf("the hour's first line past the size: %v, want ErrRotated", err)
	}
	if _, err := os.Stat(p.Path); !os.IsNotExist(err) || len(fileLines(t, p.Path+".1")) != 2 {
		t.Errorf("the file not moved whole to .1: %v", err)
	}
	turn(t, p, composeLine("down"))
	if ls := fileLines(t, p.Path); len(ls) != 1 || ls[0].Verb != "down" {
		t.Errorf("the new file: %+v", ls)
	}
}

// A line the file does not take is counted in the server's count of lines not taken (W0016).
func TestAProjectsFileCountsALineNotTaken(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	p := projectAt(t, 10, &at)
	if err := os.WriteFile(p.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := p.Turn(f, composeLine("up")); err == nil {
		t.Fatal("a file opened to read only took a line")
	}
	p.Unwrote()
	if n := UnwrittenCount(p.Unwritten); n != 2 {
		t.Errorf("lines not taken counted %d, want 2", n)
	}
}

// The sweep removes a project's file, and its rotated one, not written for the age, under the
// project's lock, a rotated file with no live one beside it by its own age; a file whose lock
// another holds, and a file written within the age, stay.
func TestSweepProjects(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	files := map[string]bool{"aa.log": true, "aa.log.1": true, "bb.log": false, "bb.log.1": true, "cc.log.1": true, "dd.log": true, "dd.log.1": true, "other": true}
	for name, aged := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if aged {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	var tried []string
	SweepProjects(dir, 24*time.Hour, now, func(path string) (func(), bool) {
		tried = append(tried, filepath.Base(path))
		return func() {}, filepath.Base(path) != "dd.log"
	})
	var left []string
	des, _ := os.ReadDir(dir)
	for _, de := range des {
		left = append(left, de.Name())
	}
	if want := "bb.log dd.log dd.log.1 other"; strings.Join(left, " ") != want {
		t.Errorf("left %q, want %q (locks tried %q)", left, want, tried)
	}
}

// Merge gives the lines of every list by time, each list's in its own order: a line that does
// not parse stays after the line before it in its list, and lines of one time keep their lists'
// order.
func TestMerge(t *testing.T) {
	t.Parallel()
	e := func(raw string) Entry { return Parse(raw) }
	at := func(min, op string) Entry {
		return e(`{"t":"2026-12-01T14:0` + min + `:00.000Z","op":"` + op + `","kind":"upload","phase":"note"}`)
	}
	server := []Entry{at("1", "s1"), e("not json s"), at("4", "s4")}
	aa := []Entry{at("0", "a0"), at("2", "a2"), e("not json a"), at("4", "a4")}
	bb := []Entry{at("3", "b3")}
	var got []string
	for _, x := range Merge(server, aa, nil, bb) {
		got = append(got, cmp.Or(x.Line.Op, x.Raw))
	}
	if want := "a0 s1 not json s a2 not json a b3 s4 a4"; strings.Join(got, " ") != want {
		t.Errorf("merged %q, want %q", strings.Join(got, " "), want)
	}
}

// ReadAll reads the log and every project's file, its rotated one included, as one by time,
// since since; a directory not there is none, and files that are no project's are left out.
func TestReadAll(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, projects := filepath.Join(dir, "activity.log"), filepath.Join(dir, "projects")
	line := func(min, op string) string {
		return `{"t":"2026-12-01T14:0` + min + `:00.000Z","op":"` + op + `","kind":"upload","phase":"note"}` + "\n"
	}
	for name, body := range map[string]string{
		path:                               line("1", "s1") + line("5", "s5"),
		ProjectFile(projects, "aa") + ".1": line("0", "a0"),
		ProjectFile(projects, "aa"):        line("2", "a2"),
		ProjectFile(projects, "bb"):        line("3", "b3") + line("6", "b6"),
		filepath.Join(projects, "other"):   line("4", "x4"),
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct{ projects, want string }{
		{projects, "a0 s1 a2 b3 s5 b6"},
		{filepath.Join(dir, "none"), "s1 s5"},
	} {
		r, err := ReadAll(path, c.projects, since)
		var got []string
		for _, e := range r.Entries {
			got = append(got, e.Line.Op)
		}
		if err != nil || strings.Join(got, " ") != c.want || len(r.Unread) != 0 {
			t.Errorf("%s: %v, read %q, want %q, unread %q", c.projects, err, got, c.want, r.Unread)
		}
	}
}

// Review round 1 of refactor/activity-door-facts, a bug: a project whose live file is gone with
// its rotated one left (a door's rotation whose retry ran past its bound, or a door ended right
// after the rename, the user then removed) has its rotated file's lines left out of the admin's
// read: ReadProjects lists the live files alone (projectFiles), and ReadSince of a live file not
// there is none. Its lines stay on disk until the sweep, unread by --activity.
func TestReadAllReadsARotatedFileWithoutItsLiveOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, projects := filepath.Join(dir, "activity.log"), filepath.Join(dir, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(min, op string) string {
		return `{"t":"2026-12-01T14:0` + min + `:00.000Z","op":"` + op + `","kind":"upload","phase":"note"}` + "\n"
	}
	for name, body := range map[string]string{path: line("1", "s1"), ProjectFile(projects, "cc") + ".1": line("2", "c2")} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ReadAll(path, projects, time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
	var got []string
	for _, e := range r.Entries {
		got = append(got, e.Line.Op)
	}
	if err != nil || strings.Join(got, " ") != "s1 c2" {
		t.Errorf("a rotated file with no live one beside it: %v, read %q, want s1 c2", err, got)
	}
}
