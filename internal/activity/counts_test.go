package activity

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
)

// countedLog is a log with its counter's file in a test's directory, and a reader of its lines.
func countedLog(t *testing.T) (Log, func() []Line) {
	t.Helper()
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten"), Counts: filepath.Join(dir, "counts")}
	if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return g, func() []Line {
		b, err := os.ReadFile(g.Path)
		if err != nil {
			t.Fatal(err)
		}
		var ls []Line
		for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if raw == "" {
				continue
			}
			var l Line
			if err := json.Unmarshal([]byte(raw), &l); err != nil {
				t.Fatalf("%q: %v", raw, err)
			}
			ls = append(ls, l)
		}
		return ls
	}
}

// execOn is a compose exec on service, by by, at a terminal or not.
func execOn(service, by string, tty bool) Line {
	return Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Release: "20261201140000", Verb: "exec", Service: service, By: by, TTY: tty, Op: "1764597611.3fa2c1", Pid: 4242}
}

// The counter: a key's first line in an hour written in full and the next ones counted; the
// count written as one line of the key's fields once its hour has passed, by the key's next
// call, by another key's or by Flush, with its hour and last time as fields (RFC 3339, UTC) and
// in its words the count alone, its entry gone after; a key counted
// once has no count line; the running hour never flushed; an entry from a later hour (a clock
// set back) flushed as any; a masked --env and an --env --show, a person's exec at a terminal and
// a job's, two keys; an uncounted line (a word that changes containers, an interactive shell)
// written in full each time.
func TestAppendCounted(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for i := range 3 {
		l := execOn("web", "ana@laptop", false)
		l.T = Time(h.Add(time.Duration(i) * time.Minute))
		g.appendCounted(l, h.Add(time.Duration(i)*time.Minute))
	}
	g.appendCounted(execOn("web", "ana@laptop", true), h.Add(4*time.Minute))
	g.appendCounted(execOn("db", "ana@laptop", false), h.Add(5*time.Minute))
	g.appendCounted(Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up"}, h.Add(6*time.Minute))
	g.appendCounted(Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up"}, h.Add(7*time.Minute))
	g.appendCounted(Line{Kind: KindShell, Phase: PhaseExec, Env: "shop/prod", Service: "web", Interactive: true}, h.Add(8*time.Minute))
	g.appendCounted(Line{Kind: KindShell, Phase: PhaseExec, Env: "shop/prod", Service: "web", Interactive: true}, h.Add(8*time.Minute))
	g.appendCounted(Line{Kind: KindRead, Phase: PhaseNote, Env: "shop/prod", What: ReadEnv}, h.Add(9*time.Minute))
	g.appendCounted(Line{Kind: KindRead, Phase: PhaseNote, Env: "shop/prod", What: ReadEnv, Shown: true}, h.Add(9*time.Minute))
	g.flush(h.Add(59 * time.Minute))
	if got := len(lines()); got != 9 {
		t.Fatalf("within the hour, %d lines: %+v", got, lines())
	}
	// The next hour: the web exec's count written by another key's call, then nothing more.
	g.appendCounted(Line{Kind: KindForward, Phase: PhaseExec, Env: "shop/prod", Service: "db", Port: 5432}, h.Add(time.Hour+time.Minute))
	ls := lines()
	if len(ls) != 11 {
		t.Fatalf("past the hour, %d lines: %+v", len(ls), ls)
	}
	count := ls[9]
	if count.Kind != KindCompose || count.Service != "web" || count.Count != 2 || count.Hour != "2026-12-01T14:00:00Z" || count.Last != Time(h.Add(2*time.Minute)) || count.TTY || count.Op != "" || count.Pid != 0 {
		t.Errorf("the count's line: %+v", count)
	}
	// Its words say the count, its times left to its fields, said in a reader's zone.
	if !strings.HasSuffix(count.Msg, ", 2 more") {
		t.Errorf("the count's words: %q", count.Msg)
	}
	if got := CountTimes(count, time.FixedZone("", -3*3600)); got != " between 11:00 and 12:00, the last at 11:02" {
		t.Errorf("the count's times three hours west of UTC: %q", got)
	}
	if ls[10].Kind != KindForward || ls[10].Count != 0 {
		t.Errorf("the next hour's first line: %+v", ls[10])
	}
	g.flush(h.Add(2 * time.Hour))
	if got := len(lines()); got != 11 {
		t.Errorf("a key counted once wrote a count: %+v", lines()[11:])
	}
	// A clock set back: an entry from a later hour is no running one, flushed as any.
	g.appendCounted(execOn("web", "", false), h.Add(3*time.Hour))
	g.appendCounted(execOn("web", "", false), h.Add(3*time.Hour))
	g.appendCounted(Line{Kind: KindForward, Phase: PhaseExec, Env: "shop/prod", Service: "db", Port: 5432}, h)
	if ls := lines(); ls[len(ls)-2].Count != 1 || ls[len(ls)-2].Hour != "2026-12-01T17:00:00Z" {
		t.Errorf("a later hour's count after the clock went back: %+v", ls[len(ls)-2:])
	}
}

// What makes the counter write a counted line in full rather than count it: its file's lock
// held, a file that does not parse, MaxCounted keys held, or no file for it; and a file whose
// past hour holds MaxCounted keys drains at the next call, before the cap is tested.
func TestAppendCountedWritesInFull(t *testing.T) {
	t.Parallel()
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	twice := func(t *testing.T, g Log) int {
		t.Helper()
		g.appendCounted(execOn("web", "", false), h)
		g.appendCounted(execOn("web", "", false), h)
		b, _ := os.ReadFile(g.Path)
		return strings.Count(string(b), "\n")
	}
	t.Run("lock held", func(t *testing.T) {
		t.Parallel()
		g, _ := countedLog(t)
		f, err := os.OpenFile(g.Counts, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if n := twice(t, g); n != 2 {
			t.Errorf("%d lines", n)
		}
	})
	t.Run("no file", func(t *testing.T) {
		t.Parallel()
		g, _ := countedLog(t)
		g.Counts = ""
		if n := twice(t, g); n != 2 {
			t.Errorf("%d lines", n)
		}
	})
	t.Run("does not parse", func(t *testing.T) {
		t.Parallel()
		g, _ := countedLog(t)
		// A new value's start on an old one's tail: an empty file, the hour's counts lost.
		if err := os.WriteFile(g.Counts, []byte(`{"a":{"line":{}}}`+"\n"+`,"hour":"x"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if n := twice(t, g); n != 1 {
			t.Errorf("%d lines", n)
		}
	})
	full := func(hour string) counts {
		c := counts{}
		for i := range MaxCounted {
			c[countKey(Line{Kind: KindCompose, Verb: "exec", Port: i})] = &countEntry{Hour: hour, Line: Line{Kind: KindCompose, Phase: PhaseExec, Verb: "exec"}}
		}
		return c
	}
	t.Run("full", func(t *testing.T) {
		t.Parallel()
		g, _ := countedLog(t)
		b, _ := json.Marshal(full(h.Format(HourFormat)))
		if err := os.WriteFile(g.Counts, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if n := twice(t, g); n != 2 {
			t.Errorf("%d lines", n)
		}
	})
	t.Run("full of a past hour", func(t *testing.T) {
		t.Parallel()
		g, _ := countedLog(t)
		b, _ := json.Marshal(full(h.Add(-time.Hour).Format(HourFormat)))
		if err := os.WriteFile(g.Counts, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if n := twice(t, g); n != 1 {
			t.Errorf("%d lines", n)
		}
	})
}

// Writers at once each write their line in full or count it, never both and never neither:
// the lines in full plus the counts' sum is the calls'. The file, once written, is never seen
// empty by a reader meanwhile.
func TestAppendCountedAtOnce(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	stop := make(chan struct{})
	empty := make(chan string, 1)
	go func() {
		// Empty only as it is made, before its first write.
		written := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := os.ReadFile(g.Counts)
			if err == nil && len(b) > 0 {
				written = true
			}
			if err == nil && len(b) == 0 && written {
				select {
				case empty <- "seen empty":
				default:
				}
			}
		}
	}()
	var wg sync.WaitGroup
	const writers, each = 8, 25
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				g.appendCounted(execOn("web", "", w%2 == 0), h)
			}
		}()
	}
	wg.Wait()
	g.flush(h.Add(time.Hour))
	close(stop)
	// Two keys (tty and not): each a first line, and a count line holding the rest.
	ls := lines()
	calls := 0
	for _, l := range ls {
		if l.Count > 0 {
			calls += l.Count
		} else {
			calls++
		}
	}
	if calls != writers*each {
		t.Errorf("%d calls accounted for of %d: %+v", calls, writers*each, ls)
	}
	select {
	case w := <-empty:
		t.Error(w)
	default:
	}
}

// The reader's pending counts: read with no lock, each as the count line it will be, its state
// so-far while its hour runs and due past it; a key counted once none; printed as a pending line
// that Parse tells from the log's.
func TestPendingCounts(t *testing.T) {
	t.Parallel()
	g, _ := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for range 3 {
		g.appendCounted(execOn("web", "", false), h)
	}
	g.appendCounted(execOn("db", "", false), h)
	ps := pendingLines(g.Counts, h.Add(time.Minute))
	if len(ps) != 1 || ps[0].State != PendingSoFar || ps[0].Line.Count != 2 || ps[0].Line.Service != "web" {
		t.Fatalf("pending within the hour: %+v", ps)
	}
	if ps := pendingLines(g.Counts, h.Add(time.Hour)); len(ps) != 1 || ps[0].State != PendingDue {
		t.Errorf("pending past the hour: %+v", ps)
	}
	e := Parse(PendingLine(ps[0]))
	if !e.Parsed || e.Pending != PendingSoFar || e.Line.Count != 2 || !strings.HasSuffix(e.Line.Msg, ", 2 more") {
		t.Errorf("a pending line read back: %+v", e)
	}
	if e := Parse(OpenLine(OpenRunning, Line{Kind: KindRelease, Phase: PhaseStart})); e.Pending != "" || e.Open != OpenRunning {
		t.Errorf("an open line read as pending: %+v", e)
	}
	if err := os.WriteFile(g.Counts, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ps := pendingLines(g.Counts, h); len(ps) != 0 {
		t.Errorf("a file that does not parse: %+v", ps)
	}
}

// A flush of many keys is one Append: its lines land in order, one that does not encode left
// out and the others written.
func TestAppendSeveralLinesAtOnce(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	g.Append(Line{Kind: KindSwitch, Phase: PhaseNote, Release: "1"}, Line{Kind: "nothing"}, Line{Kind: KindSwitch, Phase: PhaseNote, Release: "2"})
	if ls := lines(); len(ls) != 2 || ls[0].Release != "1" || ls[1].Release != "2" {
		t.Errorf("%+v", ls)
	}
}

// Every kind says its phase in the registry, only a kind that can be counted has a key, and
// only a lock given up belongs to an operation open around it alone (OpenOnly), a note.
func TestKindsPhases(t *testing.T) {
	t.Parallel()
	for _, k := range Kinds {
		switch k.Phase {
		case PhaseStart, PhaseEnd, PhaseNote, PhaseExec:
		default:
			t.Errorf("%s: phase %q", k.Name, k.Phase)
		}
		if k.OpenOnly != (k.Name == KindLockGaveUp) || k.OpenOnly && k.Phase != PhaseNote {
			t.Errorf("%s: open only %v", k.Name, k.OpenOnly)
		}
		// Worded from its record alone: a destroy's, whose environment may be gone, and the
		// server's own operations, which run in none.
		if want := slices.Contains([]string{KindDestroy, KindGC, KindProjectUserAdd, KindProjectUserRemove, KindProjectUserDestroy}, k.Name); k.RecordCut != want || k.RecordCut && k.Phase != PhaseStart {
			t.Errorf("%s: its cut from its record alone %v", k.Name, k.RecordCut)
		}
	}
	for _, name := range []string{KindCompose, KindShell, KindForward, KindRead, KindAdminCode} {
		if k, _ := KindOf(name); k.CountKey == nil {
			t.Errorf("%s has no count key", name)
		}
	}
	for _, c := range []struct {
		l       Line
		counted bool
	}{
		{Line{Kind: KindCompose, Verb: "exec"}, true},
		{Line{Kind: KindCompose, Verb: "cp"}, true},
		{Line{Kind: KindCompose, Verb: "up"}, false},
		{Line{Kind: KindCompose}, false},
		{Line{Kind: KindShell, Service: "web"}, true},
		{Line{Kind: KindShell, Service: "web", Interactive: true}, false},
		{Line{Kind: KindCommand, Command: "deploy"}, false},
	} {
		if _, counted := countedKey(c.l); counted != c.counted {
			t.Errorf("%+v counted %v", c.l, counted)
		}
	}
}

// A count is never lost to a log that does not take a line (a rotation outlasting the writer's
// wait, a disk full for a moment): a flush the log did not take keeps its counts owed, counted
// not taken once however often tried again, a run of the same key in the next hour leaves them
// owed under their hour and is written in full, and counted from only once the log took it; the
// next flush the log takes writes them.
func TestCountsOwedWhileTheLogTakesNone(t *testing.T) {
	t.Parallel()
	g, lines := countedLog(t)
	h := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	for i := range 5 {
		g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Duration(i)*time.Minute))
	}
	if got := len(lines()); got != 1 {
		t.Fatalf("five execs in an hour wrote %d lines, want the first alone", got)
	}
	away := g.Path + ".1"
	if err := os.Rename(g.Path, away); err != nil {
		t.Fatal(err)
	}
	g.flush(h.Add(time.Hour + time.Minute))
	g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Hour+2*time.Minute))
	if err := os.Rename(away, g.Path); err != nil {
		t.Fatal(err)
	}
	// Tried again with the log still away, its directory gone so no open waits out a rotation.
	gone := g
	gone.Path = filepath.Join(filepath.Dir(g.Path), "gone", "activity.log")
	for i := range 3 {
		gone.flush(h.Add(time.Hour + time.Duration(5+i)*time.Second))
	}
	// The owed count and the run's own line, each counted once.
	if got := len(lines()); got != 1 || UnwrittenCount(g.Unwritten) != 2 {
		t.Fatalf("with the log away: %d lines, %d counted not taken, want 1 and 2", got, UnwrittenCount(g.Unwritten))
	}
	// The log back: the next run writes the past hour's count, then its own line in full.
	g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Hour+3*time.Minute))
	g.appendCounted(execOn("web", "ana@laptop", false), h.Add(time.Hour+4*time.Minute))
	ls := lines()
	if len(ls) != 3 || ls[1].Count != 4 || ls[1].Service != "web" || ls[1].Hour != "2026-12-01T14:00:00Z" || ls[2].Count != 0 {
		t.Errorf("the log back: %+v\nwant the first line, its hour's count of 4, then the next hour's first", ls)
	}
	g.flush(h.Add(2*time.Hour + time.Minute))
	if ls := lines(); len(ls) != 4 || ls[3].Count != 1 || ls[3].Hour != "2026-12-01T15:00:00Z" {
		t.Errorf("the next hour's count: %+v", ls[3:])
	}
}

// forking starts commands in the background until the test ends, as the deploy user's devopsy
// does beside a sweep: a fork in flight holds a copy of every descriptor until its exec.
func forking(t *testing.T) {
	t.Helper()
	stop := make(chan struct{})
	var forks sync.WaitGroup
	for range 8 {
		forks.Add(1)
		go func() {
			defer forks.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	t.Cleanup(func() {
		close(stop)
		forks.Wait()
	})
}

// lockFree says whether file's lock is free right now, letting it go again at once.
func lockFree(t *testing.T, file string) bool {
	t.Helper()
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ok, err := pathlock.TryFlock(f, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}
	return ok
}

// The counts file's lock is free the moment a write of it ends, whatever the process forks
// meanwhile: it is let go before its file is closed (pathlock.Release), so a counted line
// right after one never finds it held and writes its line whole.
func TestCountsLockLetGoBesideForks(t *testing.T) {
	t.Parallel()
	g, _ := countedLog(t)
	forking(t)
	held := 0
	for range 200 {
		g.AppendCounted(execOn("web", "", false))
		if !lockFree(t, g.Counts) {
			held++
		}
	}
	if held > 0 {
		t.Errorf("the counts' lock still held right after %d of 200 writes", held)
	}
}

// A claim counted is a claim still: the count of a project user's claimed lines of one key in an
// hour (a read, a forward) is that user's and its project's and marked a claim, in the admin's
// pending rows and in its line once the hour is past, as the key's first line was; and a count
// the door kept is written, never dropped and counted against the server.
func TestAClaimsCountIsTheClaimsStill(t *testing.T) {
	t.Parallel()
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	for _, ask := range []Line{
		{Kind: KindRead, Phase: PhaseNote, Env: "shop/prod", What: ReadEnv, By: "admin@example.com"},
		{Kind: KindForward, Phase: PhaseExec, Env: "shop/prod", Service: "db", Port: 5432, By: "admin@example.com"},
	} {
		t.Run(ask.Kind, func(t *testing.T) {
			t.Parallel()
			g, _ := doorTestLog(t)
			root := filepath.Join(filepath.Dir(g.Path), "turns")
			state := filepath.Join(root, who.Project, "state")
			claim, err := Claimed(ask, "shop")
			if err != nil {
				t.Fatal(err)
			}
			// As the door fills a claim (doorLines.fill).
			claim.As, claim.Project, claim.User = who.As, who.Project, "deploy"
			if got := fateNames(doorTurns(t, g, state, who, DoorCapsOf(0), claim, claim, claim)); !slices.Equal(got, []string{"written", "counted", "counted"}) {
				t.Fatalf("the fates of one claim asked three times: %v", got)
			}
			ps := DoorPendingLines(root, liveOwners(who), nil)
			if len(ps) != 1 || ps[0].Line.Count != 2 {
				t.Fatalf("the pending counts: %+v", ps)
			}
			if l := ps[0].Line; !l.Claim || l.As != who.As || l.Project != who.Project {
				t.Errorf("a claim's pending count, as the admin's --activity gets it: claim %v, as %q, project %q, by %q", l.Claim, l.As, l.Project, l.By)
			}
			// The hour over: the state as a past hour's, then a flush's turn.
			st := ReadDoorState(state)
			st.Hour = "2000-01-01T00:00:00Z"
			for _, e := range st.Counts {
				e.Hour = st.Hour
			}
			if err := st.write(state); err != nil {
				t.Fatal(err)
			}
			if err := flushTurn(t, g, state, who); err != nil {
				t.Fatal(err)
			}
			counts := countLines(t, g.Path)
			if len(counts) != 1 || counts[0].Count != 2 || !counts[0].Claim || counts[0].As != who.As || counts[0].Project != who.Project {
				t.Errorf("the count's line once its hour is past, want one of 2, the user's claim: %+v", counts)
			}
			if n := UnwrittenCount(g.Unwritten); n != 0 {
				t.Errorf("%d line(s) counted unwritten for the server (W0016) by a project user's claims", n)
			}
		})
	}
}
