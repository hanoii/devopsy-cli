package activity

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// TestEncode keeps a line's form: its keys in a fixed order, the time first, empty fields
// left out, its words from its kind's (an upgrade to an older release worded as the downgrade
// it is), and a kind not in the registry refused.
func TestEncode(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 14, 2, 11, 412_000_000, time.UTC)
	b, err := Encode(Line{Op: "1764597611.3fa2c1", Kind: KindUpgrade, Phase: PhaseEnd, Result: ResultOK, V: "v0.80.0", Was: "v0.79.1", User: "devopsy", Msg: "ignored"}, now, MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"upgrade","phase":"end","result":"ok","v":"v0.80.0","was":"v0.79.1","user":"devopsy","msg":"devopsy upgraded from v0.79.1 to v0.80.0"}` + "\n"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	if k, _ := KindOf(KindUpgrade); k.Words(Line{Kind: KindUpgrade, Phase: PhaseEnd, Result: ResultOK, V: "0.79.1", Was: "0.80.0"}) != "devopsy downgraded from 0.80.0 to 0.79.1" {
		t.Errorf("a downgrade's words: %q", k.Words(Line{Kind: KindUpgrade, Phase: PhaseEnd, Result: ResultOK, V: "0.79.1", Was: "0.80.0"}))
	}
	if _, err := Encode(Line{Kind: "nothing", Phase: PhaseEnd}, now, MaxLine); err == nil {
		t.Error("a kind not in the registry was encoded")
	}
}

// TestEncodeCaps keeps a line within its cap: its words cut first, said in them, then its
// lists counted instead of named.
func TestEncodeCaps(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var names []string
	for i := range 30 {
		names = append(names, fmt.Sprintf("item-%02d-%s", i, strings.Repeat("x", 40)))
	}
	l := Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}
	l.SetChanged(names)
	if len(l.Changed) != MaxList || l.More != 10 {
		t.Fatalf("a list of 30 kept %d and counted %d more", len(l.Changed), l.More)
	}
	full, err := Encode(l, now, MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	for _, max := range []int{len(full) - 1, 400} {
		b, err := Encode(l, now, max)
		if err != nil {
			t.Fatalf("cap %d: %v", max, err)
		}
		if len(b) > max {
			t.Errorf("cap %d: a line of %d bytes", max, len(b))
		}
		var got Line
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.Msg != cutWords {
			t.Errorf("cap %d: words %q, not said cut", max, got.Msg)
		}
		if max == 400 && (len(got.Changed) != 0 || got.More != 30) {
			t.Errorf("cap 400: kept %d names and %d more, want none and 30", len(got.Changed), got.More)
		}
	}
	if _, err := Encode(l, now, 20); err == nil {
		t.Error("a line over its cap with nothing left to cut was encoded")
	}
	// A --vars edit's names left as they were, capped and counted alike, go before the names it
	// changed: what changed is what the line is for.
	v := Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK}
	v.SetChanged(names[:2])
	v.SetSame(names)
	if len(v.Same) != MaxList || v.SameMore != 10 {
		t.Fatalf("30 names left as they were kept %d and counted %d more", len(v.Same), v.SameMore)
	}
	b, err := Encode(v, now, 400)
	if err != nil {
		t.Fatal(err)
	}
	var got Line
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Changed) != 2 || got.More != 0 || len(got.Same) != 0 || got.SameMore != 30 {
		t.Errorf("cap 400: kept %d changed and %d more, %d same and %d more, want 2, 0, 0, 30", len(got.Changed), got.More, len(got.Same), got.SameMore)
	}
}

// TestAppendAtOnce keeps lines of writers at once whole: none lost, none split.
func TestAppendAtOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := os.WriteFile(g.Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 50
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				g.Append(Line{Op: fmt.Sprintf("%d.%06x", w, i), Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
			}
		}()
	}
	wg.Wait()
	r, err := ReadSince(g.Path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range r.Entries {
		if !e.Parsed {
			t.Fatalf("a line that does not parse: %q", e.Raw)
		}
		seen[e.Line.Op] = true
	}
	if len(r.Entries) != writers*each || len(seen) != writers*each {
		t.Errorf("%d lines, %d ops, want %d", len(r.Entries), len(seen), writers*each)
	}
	if _, err := os.Stat(g.Unwritten); err == nil {
		t.Error("lines the log took were counted as unwritten")
	}
}

// TestAppendUnwritten keeps what the writer counts: a log whose directory is gone, at once,
// with no wait for logrotate's create; a log missing in its directory, after that wait; and
// the count goes once a line goes through.
func TestAppendUnwritten(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	line := Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}
	none := Log{Path: filepath.Join(dir, "none", "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	start := time.Now()
	none.Append(line)
	if UnwrittenCount(none.Unwritten) != 1 || time.Since(start) >= reopenWait {
		t.Errorf("a line with no log's directory: %d counted in %v", UnwrittenCount(none.Unwritten), time.Since(start))
	}
	if err := os.Remove(none.Unwritten); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: none.Unwritten}
	start = time.Now()
	g.Append(line)
	g.Append(line)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("two lines with no log took %v", took)
	}
	if _, err := os.Stat(g.Path); err == nil {
		t.Fatal("the writer made the log")
	}
	if n := UnwrittenCount(g.Unwritten); n != 2 {
		t.Errorf("%d lines counted, want 2", n)
	}
	if err := os.WriteFile(g.Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	g.Append(line)
	if n := UnwrittenCount(g.Unwritten); n != 0 {
		t.Errorf("%d lines still counted once one went through", n)
	}
}

// TestReadSince reads the log and its rotated files oldest first, a compressed one included,
// skips what is older than since, and lists a rotated file it cannot read.
func TestReadSince(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	line := func(day int) string {
		b, err := Encode(Line{T: Time(base.AddDate(0, 0, day)), Op: fmt.Sprintf("%d.000000", day), Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}, base, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var gz bytes.Buffer
	z := gzip.NewWriter(&gz)
	z.Write([]byte(line(1) + line(2)))
	z.Close()
	// Each file last written on its last line's day, as logrotate leaves them; a file of
	// day 0 is never opened. A rotated file's last line with no newline is read (it is written
	// no more), the live log's left for the next read (still being written).
	files := []struct {
		name, text string
		day        int
	}{
		{path + ".4.gz", "not gzip, never opened", 0},
		{path + ".3.gz", "not gzip", 5},
		{path + ".2.gz", gz.String(), 2},
		{path + ".1", line(3) + "not json", 3},
		{path, line(4) + `{"op":"being written`, 4},
	}
	for _, f := range files {
		if err := os.WriteFile(f.name, []byte(f.text), 0o640); err != nil {
			t.Fatal(err)
		}
		day := base.AddDate(0, 0, f.day)
		if err := os.Chtimes(f.name, day, day); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ReadSince(path, base.AddDate(0, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range r.Entries {
		got = append(got, e.Line.Op)
		if !e.Parsed {
			got[len(got)-1] = "raw:" + e.Raw
		}
	}
	want := "2.000000 3.000000 raw:not json 4.000000"
	if strings.Join(got, " ") != want {
		t.Errorf("read %q, want %q", strings.Join(got, " "), want)
	}
	if r.Live.Offset != int64(len(line(4))) {
		t.Errorf("the live read ended at %d, want %d: past its whole lines", r.Live.Offset, len(line(4)))
	}
	if len(r.Unread) != 1 || r.Unread[0] != path+".3.gz" {
		t.Errorf("unread %v, want the one that is no gzip", r.Unread)
	}
	if _, err := ReadSince(filepath.Join(dir, "none.log"), base); err == nil {
		t.Error("no log read as an empty one")
	}
}

// docs/activity.md's table of kinds lists every kind of the registry, and no other: a kind
// written and never documented, or documented and never written, is caught here.
func TestKindsDocumented(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/activity.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(data), "\n## Kinds\n")
	table, _, _ = strings.Cut(table, "\n## ")
	listed := map[string]bool{}
	for _, line := range strings.Split(table, "\n") {
		if cells := strings.Split(line, "|"); len(cells) > 3 {
			if name := strings.Trim(strings.TrimSpace(cells[1]), "`"); name != "Kind" && !strings.HasPrefix(name, "-") {
				listed[name] = true
			}
		}
	}
	for _, k := range Kinds {
		if !listed[k.Name] {
			t.Errorf("docs/activity.md lists no %s", k.Name)
		}
		delete(listed, k.Name)
	}
	for name := range listed {
		t.Errorf("docs/activity.md lists %s, which the registry has not", name)
	}
}

// A line longer than maxRead costs only itself: kept to its first maxRead bytes, the lines
// before and after it read.
func TestReadSinceReadsAroundALineTooLong(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	now := time.Now()
	line := func(op string) string {
		b, err := Encode(Line{Op: op, Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}, now, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	text := line("1.000000") + strings.Repeat("x", maxRead+1) + "\n" + line("2.000000")
	if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	r, err := ReadSince(path, time.Time{})
	if err != nil {
		t.Fatalf("a log with one line too long does not read: %v", err)
	}
	var ops []string
	for _, e := range r.Entries {
		if e.Parsed {
			ops = append(ops, e.Line.Op)
		}
	}
	if strings.Join(ops, " ") != "1.000000 2.000000" || len(r.Entries) != 3 || len(r.Entries[1].Raw) != maxRead {
		t.Errorf("read %q around the long line, want both of devopsy's lines and the long one cut to %d bytes", ops, maxRead)
	}
}

// The writer never waits on what sits at the log's path: a pipe nobody reads takes no line,
// counted, at once; the reader takes no pipe either.
func TestAppendNeverWaitsOnAPipe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := syscall.Mkfifo(g.Path, 0o640); err != nil {
		t.Skipf("no pipe here: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("a line to a log that is a pipe nobody reads still waits after 5s")
		// A reader lets the writer go, so the test leaves no goroutine in its open.
		r, err := os.OpenFile(g.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		r.Close()
		return
	}
	if n := UnwrittenCount(g.Unwritten); n != 1 {
		t.Errorf("%d lines counted for a log that took none, want 1", n)
	}
	// The reader neither waits on it: no regular file, an error.
	if _, err := ReadSince(g.Path, time.Time{}); err == nil {
		t.Error("a log that is a pipe read as a log")
	}
}

// The writer waits out the other state a rotation shows it, a new log there, empty and not yet
// its own (logrotate's create makes it root's, then gives it to its owner), within
// reopenWait, as it does the log gone: the line lands, nothing counted.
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

// An open of the log refused is a rotation's moment by what was at its path before the open
// and after it (rotationGap), never by the look after it alone: a new log given to its owner
// and written between the open and that look holds lines by then, as a log never the caller's
// does, and only that one, the same file with lines on both sides of the open, is no rotation.
func TestRotationGapJudgedAroundTheOpen(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
	line := `{"op":"1.a","kind":"upload","phase":"note"}` + "\n"
	// put makes the file at p hold s, anyone's of the test's to open or no one's (closed), as
	// logrotate's create leaves a new log for a moment.
	put := func(p, s string, closed bool) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o640); err != nil {
			t.Fatal(err)
		}
		if closed {
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	// given gives the log at p to its owner, who writes a line.
	given := func(p string) {
		t.Helper()
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
		put(p, line, false)
	}
	none := func(string) {}
	for _, c := range []struct {
		name string
		// The log at the look before the open, what happens to it between that look and the
		// open, which is refused, and between the open and the look after it.
		start, before, since func(p string)
		want                 bool
	}{
		{"a new log not yet the caller's", func(p string) { put(p, "", true) }, none, none, true},
		{"a new log given to its owner and written since the open", func(p string) { put(p, "", true) }, none, given, true},
		{"a new log made since the look, given and written since the open", none, func(p string) { put(p, "", true) }, given, true},
		{"the log rotated since the look, its new one given and written since the open", func(p string) { put(p, line, false) }, func(p string) {
			if err := os.Rename(p, p+".1"); err != nil {
				t.Fatal(err)
			}
			put(p, "", true)
		}, given, true},
		{"a log with lines, never the caller's", func(p string) { put(p, line, true) }, none, none, false},
	} {
		path := filepath.Join(t.TempDir(), "activity.log")
		c.start(path)
		look, _ := os.Lstat(path)
		c.before(path)
		_, err := openRegular(path, os.O_RDONLY)
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%s: the open: %v, want it refused", c.name, err)
		}
		c.since(path)
		if got := rotationGap(path, look, err); got != c.want {
			t.Errorf("%s: a rotation's moment %v, want %v", c.name, got, c.want)
		}
	}
}

// The writer and the reader take no link at the log's path, which the setup refuses: a line
// written through it would land in whatever file it names (here the deploy user's config),
// counted as taken, and the reader would print that file as the log. The line is counted as not
// taken, and the read fails.
func TestAppendAndReadNeverFollowALink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	victim := filepath.Join(dir, "config.yaml")
	const before = "releases:\n  keep: 5\n"
	if err := os.WriteFile(victim, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, "devopsy")
	if err := os.Mkdir(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: filepath.Join(logs, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := os.Symlink(victim, g.Path); err != nil {
		t.Fatal(err)
	}
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != before {
		t.Errorf("a line was written through a link at the log's path, into the file it names:\n%s", got)
	}
	if n := UnwrittenCount(g.Unwritten); n != 1 {
		t.Errorf("%d lines counted as not taken by a log that is a link, want 1", n)
	}
	// The reader takes no link either: no log of its own, an error.
	if r, err := ReadSince(g.Path, time.Time{}); err == nil {
		t.Errorf("a link at the log's path read as the log, %d lines of the file it names", len(r.Entries))
	}
}

// An open record as the reader prints it reads back as its start's fields and its state; any
// other "open" is a line as it is.
func TestOpenLineParses(t *testing.T) {
	t.Parallel()
	e := Parse(OpenLine(OpenCut, Line{Op: "1.a", Kind: KindRelease, Phase: PhaseStart, Env: "shop/prod", Pid: 7}))
	if !e.Parsed || e.Open != OpenCut || e.Line.Kind != KindRelease || e.Line.Pid != 7 || e.Line.Env != "shop/prod" {
		t.Errorf("%+v", e)
	}
	if e := Parse(`{"open":{"kind":"release"},"state":"gone"}`); e.Open != "" {
		t.Errorf("a state no reader prints: %+v", e)
	}
	if e := Parse(`{"op":"1.a","kind":"release","phase":"start"}`); e.Open != "" || !e.Parsed || e.Line.Op != "1.a" {
		t.Errorf("a line: %+v", e)
	}
}

// An open removal shown from its record alone (its start not read: rotated out, or older than
// the window asked) says what it removed so far, from a record that holds the ids that went
// (RecordOf): nothing at first, then those ids, never as the ones asked or being removed.
func TestOpenRemovalFromItsRecordSaysWhatWent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindReleasesRemove, KindSnapshotRemove} {
		record := RecordOf(Line{Op: "1.a", Kind: kind, Phase: PhaseStart, Env: "shop/prod", Pid: 7, Changed: []string{"20261201000000", "20261202000000"}})
		if msg := Parse(OpenLine(OpenRunning, record)).Line.Msg; msg != strings.TrimSpace(msg) || strings.HasSuffix(msg, "removing "+removalOf(record)) {
			t.Errorf("an open %s shown from its record, nothing removed yet, says %q: a list of no ids", kind, msg)
		}
		// Its first id went, the second is being removed.
		record.Changed = []string{"20261201000000"}
		if msg := Parse(OpenLine(OpenRunning, record)).Line.Msg; strings.HasPrefix(msg, "removing "+removalOf(record)+" 20261201000000") {
			t.Errorf("an open %s shown from its record, 20261201000000 removed and 20261202000000 next, says %q: the id that went as the one being removed", kind, msg)
		}
	}
}

// Follow gives the lines written past where a read ended, a line still being written once
// whole, and through a rotation the old file's last lines, then the new file's.
func TestFollow(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	appendTo := func(p, s string) {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	appendTo(path, line("0.old"))
	r, err := ReadSince(path, time.Time{})
	if err != nil || len(r.Entries) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	var mu sync.Mutex
	var got []string
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(got, " ")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, path, r.Live, 10*time.Millisecond, func(e Entry) {
			mu.Lock()
			got = append(got, e.Line.Op)
			mu.Unlock()
		})
	}()
	wait := func(want string) {
		t.Helper()
		for start := time.Now(); seen() != want && time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
		}
		if seen() != want {
			t.Fatalf("followed %q, want %q", seen(), want)
		}
	}
	appendTo(path, line("1.a"))
	wait("1.a")
	half := line("2.b")
	appendTo(path, half[:10])
	time.Sleep(50 * time.Millisecond)
	if seen() != "1.a" {
		t.Fatalf("a line half written followed: %q", seen())
	}
	appendTo(path, half[10:]+line("3.c"))
	wait("1.a 2.b 3.c")
	// Rotated: its last line written after the move, then the new file's.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendTo(path+".1", line("4.d"))
	appendTo(path, line("5.e"))
	wait("1.a 2.b 3.c 4.d 5.e")
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// heldWhileReading is what fn allocates, in bytes.
func heldWhileReading(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// The log's readers, ReadSince and Follow, hold no more of a line than its first 64 KiB
// (maxRead): a 32 MiB line (a file filled by mistake) costs them only those bytes.
//
// Not parallel: it measures the process's allocations, which a test beside it would add to.
func TestReadersHoldNoLongLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	long := bytes.Repeat([]byte("x"), 32<<20)
	ok := `{"t":"2026-12-01T14:02:11.412Z","kind":"upgrade","phase":"end","result":"ok"}` + "\n"
	if err := os.WriteFile(path, append(append([]byte(ok), long...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	long = nil
	var r Read
	var err error
	if n := heldWhileReading(func() { r, err = ReadSince(path, time.Time{}) }); n > 8<<20 {
		t.Errorf("ReadSince allocated %d MiB for a file with one line of 32 MiB", n>>20)
	}
	if err != nil || len(r.Entries) != 2 || len(r.Entries[1].Raw) != maxRead {
		t.Errorf("%v: %d entries", err, len(r.Entries))
	}
	// Follow, the same line written past where the read ended.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	got := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Follow(ctx, path, r.Live, 10*time.Millisecond, func(Entry) { mu.Lock(); got++; mu.Unlock() })
	}()
	n := heldWhileReading(func() {
		// Made in one allocation: an append would grow it into another.
		line := bytes.Repeat([]byte("y"), 32<<20+1)
		line[len(line)-1] = '\n'
		if _, err := f.Write(line); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(ok); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); time.Since(start) < time.Minute; time.Sleep(10 * time.Millisecond) {
			mu.Lock()
			g := got
			mu.Unlock()
			if g == 2 {
				break
			}
		}
	})
	cancel()
	<-done
	if got != 2 {
		t.Fatalf("Follow passed on %d lines of 2", got)
	}
	// The line written is 32 MiB of the test's own: anything past that is the reader's.
	if n > 40<<20 {
		t.Errorf("Follow allocated %d MiB beyond the line written, for one line of 32 MiB", (n-(32<<20))>>20)
	}
}

// Follow, the log rotated between the read it starts from and its own open, reads the file
// read (found as path.1 by its inode) past where the read stopped, then the new one: what was
// written between is in the rows it shows.
func TestFollowAfterARotationSinceTheRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	appendTo := func(p, s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	appendTo(path, line("0.read"))
	r, err := ReadSince(path, time.Time{})
	if err != nil || len(r.Entries) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	// Written after the read, then the log rotated, before Follow opens it.
	appendTo(path, line("1.old"))
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendTo(path, line("2.new"))
	var mu sync.Mutex
	var got []string
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(got, " ")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, path, r.Live, 10*time.Millisecond, func(e Entry) {
			mu.Lock()
			got = append(got, e.Line.Op)
			mu.Unlock()
		})
	}()
	// The new file's line is the last it gives: once it is there, the old file's was due.
	for start := time.Now(); !strings.Contains(seen(), "2.new") && time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if seen() != "1.old 2.new" {
		t.Errorf("followed %q, want %q: the line written to the old file after the read is lost", seen(), "1.old 2.new")
	}
}

// ReadSince reads every line once through a rotation in the middle of its read (readSince's
// moved, after its first file): the live log it opened, renamed to path.1, is read whole, the
// rotated file before it under its new name, and the new log too.
func TestReadSinceThroughARotation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	write := func(p, s string) {
		t.Helper()
		if err := testfile.Write(p, []byte(s), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write(path+".1", line("1.old"))
	write(path, line("2.live"))
	rotations := 0
	r, err := readSince(path, time.Time{}, func() {
		if rotations++; rotations > 1 {
			return
		}
		for _, mv := range [][2]string{{path + ".1", path + ".2"}, {path, path + ".1"}} {
			if err := os.Rename(mv[0], mv[1]); err != nil {
				t.Fatal(err)
			}
		}
		write(path, line("3.new"))
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range r.Entries {
		got = append(got, e.Line.Op)
	}
	if strings.Join(got, " ") != "1.old 2.live 3.new" {
		t.Errorf("read %q through a rotation, want %q", strings.Join(got, " "), "1.old 2.live 3.new")
	}
	// logrotate shifts the rotated files before it renames the live log: a read that listed them
	// before the shift and opens them after reads them again, nothing lost or unread.
	path = filepath.Join(t.TempDir(), "activity.log")
	write(path+".2", line("1.old"))
	write(path+".1", line("2.rotated"))
	write(path, line("3.live"))
	shifts := 0
	r, err = readSince(path, time.Time{}, func() {
		if shifts++; shifts > 1 {
			return
		}
		for _, mv := range [][2]string{{path + ".2", path + ".3"}, {path + ".1", path + ".2"}} {
			if err := os.Rename(mv[0], mv[1]); err != nil {
				t.Fatal(err)
			}
		}
	})
	got = nil
	for _, e := range r.Entries {
		got = append(got, e.Line.Op)
	}
	if err != nil || strings.Join(got, " ") != "1.old 2.rotated 3.live" || len(r.Unread) > 0 {
		t.Errorf("read %q, unread %q (%v) through a shift, want each line once and nothing unread", strings.Join(got, " "), r.Unread, err)
	}
}

// ReadSince reads through a rotation's first moment, the log renamed and its new one not made
// yet (openPast), as the writer does: never an error, which says the server has no log.
//
// Not parallel: it checks a wait of 100 ms (reopenWait), the log made a fifth into it.
func TestReadSinceThroughARotationsRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.log")
	line := `{"op":"1.a","kind":"upload","phase":"note"}` + "\n"
	if err := testfile.Write(path+".1", []byte(line), 0o640); err != nil {
		t.Fatal(err)
	}
	made := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		made <- testfile.Write(path, nil, 0o640)
	}()
	r, err := ReadSince(path, time.Time{})
	if err := <-made; err != nil {
		t.Fatal(err)
	}
	if err != nil || len(r.Entries) != 1 {
		t.Errorf("a read during a rotation's rename: %v, %d lines", err, len(r.Entries))
	}
}

// ReadSince reads every line once while logrotate compresses a rotated file (delaycompress's
// path.2, after the rotation's create): its compresscmd writes path.2.gz beside path.2, which
// logrotate removes only once gzip ended, so for a moment both are there, path.2.gz cut short
// while gzip writes, then whole: one file per number is read (rotatedFiles), path.2, never
// path.2.gz listed as unread nor path.2's lines read twice.
func TestReadSinceWhileARotatedFileIsCompressed(t *testing.T) {
	t.Parallel()
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	var gz bytes.Buffer
	z := gzip.NewWriter(&gz)
	if _, err := z.Write([]byte(line("1.old"))); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	for name, compressed := range map[string][]byte{"gzip writing": gz.Bytes()[:gz.Len()-8], "gzip ended": gz.Bytes()} {
		path := filepath.Join(t.TempDir(), "activity.log")
		for p, b := range map[string][]byte{path + ".2": []byte(line("1.old")), path + ".2.gz": compressed, path + ".1": []byte(line("2.rotated")), path: []byte(line("3.live"))} {
			if err := testfile.Write(p, b, 0o640); err != nil {
				t.Fatal(err)
			}
		}
		r, err := ReadSince(path, time.Time{})
		var got []string
		for _, e := range r.Entries {
			got = append(got, e.Line.Op)
		}
		if err != nil || strings.Join(got, " ") != "1.old 2.rotated 3.live" || len(r.Unread) > 0 {
			t.Errorf("%s: read %q, unread %q (%v), want each line once and nothing unread", name, strings.Join(got, " "), r.Unread, err)
		}
	}
}

// Follow reads to its end the file it was reading when the log rotates, whatever name that file
// has by then: a line written to it after Follow's last poll is followed even where the file is
// no longer path.1 (rotated again, or compressed, before the next poll).
func TestFollowReadsTheOldFileByWhatItHolds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	appendTo := func(p, s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	appendTo(path, line("0.read"))
	r, err := ReadSince(path, time.Time{})
	if err != nil || len(r.Entries) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	appendTo(path, line("1.a"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []string
	// Each line is given between two polls: on the first, a line written to the file read, the
	// file moved past path.1 and a new log with a line of its own.
	err = Follow(ctx, path, r.Live, time.Millisecond, func(e Entry) {
		got = append(got, e.Line.Op)
		switch e.Line.Op {
		case "1.a":
			appendTo(path, line("2.b"))
			if err := os.Rename(path, path+".2"); err != nil {
				t.Fatal(err)
			}
			appendTo(path, line("3.c"))
		case "3.c":
			cancel()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "1.a 2.b 3.c" {
		t.Errorf("followed %q, want %q", strings.Join(got, " "), "1.a 2.b 3.c")
	}
}

// Follow goes on through a rotation's second moment, the new log there and not yet the reader's
// to open (logrotate's create makes it root's, then gives it to its owner), as the writer does
// (rotationGap): nothing read while it cannot be opened, then the old file's last line and the
// new file's.
func TestFollowThroughANewLogNotYetTheReaders(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
	path := filepath.Join(t.TempDir(), "activity.log")
	appendTo := func(p, s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	appendTo(path, line("0.read"))
	r, err := ReadSince(path, time.Time{})
	if err != nil || len(r.Entries) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	// The rotation, stopped where logrotate's create leaves the new log for a moment: the old
	// file moved, a line written to it by a writer that had it open, the new one there, empty
	// and no one's to open.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendTo(path+".1", line("1.old"))
	if err := os.WriteFile(path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(got, " ")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, path, r.Live, 10*time.Millisecond, func(e Entry) {
			mu.Lock()
			got = append(got, e.Line.Op)
			mu.Unlock()
		})
	}()
	// Its polls of that state: an end here is the bug, and nothing else is waited for.
	select {
	case err := <-done:
		t.Fatalf("Follow ended on a new log not yet the reader's to open, as a rotation leaves it for a moment: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// The log given to its owner, and written.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	appendTo(path, line("2.new"))
	for start := time.Now(); !strings.Contains(seen(), "2.new") && time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if seen() != "1.old 2.new" {
		t.Errorf("followed %q, want %q", seen(), "1.old 2.new")
	}
}

// A line cut short in its write (a writer killed between two pages), the next line appended to
// it, costs only itself: the next line is read as it was written, from its start, and what
// stands before it is shown as the cut line it is, for every cut of every line, whatever its
// fields hold; a line that parses, and a line of the reader's own print, are read whole.
func TestReaderReadsALineCutShort(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(3, 4))
	now := time.Now()
	for range 20 {
		a, err := Encode(randomDoorLine(r), now, MaxDoorLine)
		if err != nil {
			t.Fatal(err)
		}
		next := randomDoorLine(r)
		b, err := Encode(next, now, MaxDoorLine)
		if err != nil {
			t.Fatal(err)
		}
		after, _ := Encode(Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultOK}, now, MaxLine)
		for cut := 1; cut < len(a)-1; cut++ {
			in := bytes.Join([][]byte{a[:cut], b, after}, nil)
			es, _, err := readLines(bytes.NewReader(in), time.Time{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(es) != 3 || es[0].Parsed || es[0].Raw != string(a[:cut]) || !es[1].Parsed || es[1].Line.Kind != next.Kind ||
				es[1].Line.Env != next.Env || es[1].Line.As != next.As || !es[2].Parsed {
				t.Fatalf("a line cut at %d of %d: %d entries, the first parsed %v", cut, len(a), len(es), len(es) > 0 && es[0].Parsed)
			}
		}
		es, _, _ := readLines(bytes.NewReader(append(a, b...)), time.Time{}, false)
		if len(es) != 2 || !es[0].Parsed || !es[1].Parsed {
			t.Fatalf("two whole lines: %d entries", len(es))
		}
	}
	for _, raw := range []string{
		OpenLine(OpenRunning, Line{Kind: KindRelease, Phase: PhaseStart, Held: lineStart}),
		PendingLine(Pending{State: PendingDue, Line: Line{Kind: KindAdminCode, Phase: PhaseNote, Count: 2}}),
		`cut` + OpenLine(OpenCut, Line{Kind: KindRelease, Phase: PhaseStart}),
	} {
		if es := parseLogLine(raw); len(es) != 1 {
			t.Errorf("%s: read as %d entries", raw, len(es))
		}
	}
}
