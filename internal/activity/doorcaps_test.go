package activity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
)

// doorTurns runs a turn for each of ls on log under who's state in dir, as the door does one
// line at a time, and gives the log's lines and each turn's fate.
func doorTurns(t *testing.T, g Log, file string, who DoorWho, caps DoorCaps, ls ...Line) []Fate {
	t.Helper()
	var fates []Fate
	for _, l := range ls {
		f, err := g.DoorTurn(file, who, caps, &l, DoorGaveUpLine(who), DoorFlushMax, func() {})
		if err != nil {
			t.Fatal(err)
		}
		fates = append(fates, f)
	}
	return fates
}

// logLinesAt are the lines of the log at path, as the reader reads them.
func logLinesAt(t *testing.T, path string) []Line {
	t.Helper()
	b, _ := os.ReadFile(path)
	var ls []Line
	for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		// As the reader reads it: a line cut short, and the line appended after it.
		for _, e := range parseLogLine(raw) {
			if raw != "" && e.Parsed {
				ls = append(ls, e.Line)
			}
		}
	}
	return ls
}

// liveOwners are owners (FlushDoorTurns') naming each of whos live, by its id, under the
// default caps, at its id's level.
func liveOwners(whos ...DoorWho) func(string) (DoorOwner, bool) {
	return func(name string) (DoorOwner, bool) {
		for _, w := range whos {
			if w.Project == name {
				return DoorOwner{Who: w, Caps: DoorCapsOf(0), Level: name + "/"}, true
			}
		}
		return DoorOwner{}, false
	}
}

// stampTest stamps a flush's line as the test's process.
func stampTest(l *Line) { l.User, l.Pid = "deploy", os.Getpid() }

func doorTestLog(t *testing.T) (Log, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return Log{Path: path, Unwritten: filepath.Join(dir, "unwritten"), Max: MaxDoorLine}, filepath.Join(dir, "door", "state")
}

// A project's lines spend their places by being in the log: a counted kind's first of a key is
// written and the rest of its key only counted; a kind on an environment past its cap, and a
// sort past its total, are counted under what they went over by, behind one not-written line
// each; a cap spends no total, and another project's lines spend none of this one's. The state
// is read from the log each turn, so a turn's line is found by the next.
func TestDoorTurnCapsByTheLog(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 5, Cap: 2, Keys: 1}
	fact := func(kind, env, verb string) Line {
		k, _ := KindOf(kind)
		return Line{Kind: kind, Phase: k.Phase, Env: env, Verb: verb, As: who.As, Project: who.Project}
	}
	exec := fact(KindCompose, "shop/prod", "exec")
	up := fact(KindCompose, "shop/prod", "up")
	fates := doorTurns(t, g, state, who, caps,
		exec, exec, exec, // the first written, then counted
		up, up, up, up, // two written, the cap's not-written line, then counted under it
		fact(KindCompose, "shop/dev", "up"), fact(KindCompose, "shop/qa", "up"), // the total's last
		fact(KindCompose, "shop/x", "up"), fact(KindCompose, "shop/y", "up"), // over the total
	)
	want := []Fate{FateWritten, FateCounted, FateCounted, FateWritten, FateWritten, FateOver, FateCounted, FateWritten, FateWritten, FateOver, FateCounted}
	if strings.Join(fateNames(fates), " ") != strings.Join(fateNames(want), " ") {
		t.Errorf("fates %v, want %v", fateNames(fates), fateNames(want))
	}
	// Another project's lines in the log spend nothing of this one's.
	other := DoorWho{As: "devopsy-blog", Project: "00000000000000bb"}
	o := up
	o.As, o.Project = other.As, other.Project
	if f := doorTurns(t, g, filepath.Join(filepath.Dir(state), "..", "blog", "state"), other, caps, o); f[0] != FateWritten {
		t.Errorf("another project's first line: %v", fateNames(f))
	}
	var nw []Line
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindNotWritten {
			nw = append(nw, l)
		}
	}
	// The total's line is of no one environment: its project's, by name (for).
	if len(nw) != 2 || nw[0].Env != "shop/prod" || nw[0].For != "" || nw[0].Capped != KindCompose || nw[0].Verb != "up" || nw[1].Env != "" || nw[1].For != "shop" || nw[1].Verb != "up" {
		t.Errorf("the not-written lines: %+v", nw)
	}
	st := ReadDoorState(state)
	if c := st.Counts; len(c) != 3 {
		t.Errorf("the counts only counted: %+v", c)
	}
}

func fateNames(fs []Fate) []string {
	var s []string
	for _, f := range fs {
		s = append(s, [...]string{"written", "counted", "over"}[f])
	}
	return s
}

// A new hour owes the counts of the last, which the next turn appends before its own line and
// takes off its state itself once its write is checked, and a later read finds no count owed to
// write again. A flush's turn has no line of its own, and a state with nothing owed is quiet.
func TestDoorTurnOwesAnHoursCounts(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	// The hour over: the state as a past hour's.
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	if st.Quiet(time.Now()) {
		t.Error("a state with an hour's counts over is quiet")
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	var counted []Line
	for _, l := range logLinesAt(t, g.Path) {
		if l.Count > 0 {
			counted = append(counted, l)
		}
	}
	if len(counted) != 1 || counted[0].Count != 2 || counted[0].Hour != "2000-01-01T00:00:00Z" {
		t.Fatalf("the count's line: %+v", counted)
	}
	if st := ReadDoorState(state); len(st.Owed) != 0 || !st.Quiet(time.Now()) {
		t.Errorf("owed once its own turn wrote its line: %+v", st.Owed)
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := len(logLinesAt(t, g.Path)); n != 2 {
		t.Errorf("the count's line written again: %d lines", n)
	}
}

// A flush writes what each project's state owes, the lock tried once and a held one skipped,
// and removes the directory of a user no longer live once it owes nothing, a live one kept,
// and the read lock of a user no longer live (DoorReadSuffix), a live one's kept; the pending
// counts read from the states with nothing written, one a turn wrote left out.
func TestFlushDoorTurns(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	exec := func(as, id string) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: as, Project: id}
	}
	// Three projects, each with a count of a past hour: a live one, one gone, one held.
	for _, id := range []string{"live", "gone", "held"} {
		who := DoorWho{As: "devopsy-" + id, Project: id}
		state := filepath.Join(root, id, "state")
		doorTurns(t, g, state, who, DoorCapsOf(0), exec(who.As, id), exec(who.As, id))
		st := ReadDoorState(state)
		st.Hour = "2000-01-01T00:00:00Z"
		for _, e := range st.Counts {
			e.Hour = st.Hour
		}
		if err := st.write(state); err != nil {
			t.Fatal(err)
		}
	}
	// A live user with nothing for the log, left alone.
	if err := os.MkdirAll(filepath.Join(root, "quiet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := len(DoorPendingLines(root, nil, nil)); n != 3 {
		t.Errorf("pending before the flush: %d, want 3", n)
	}
	held, err := os.OpenFile(filepath.Join(root, "held", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if ok, err := pathlock.TryFlock(held, syscall.LOCK_EX); !ok || err != nil {
		t.Fatal("the held lock", err)
	}
	for _, id := range []string{"live", "gone", "former"} {
		if err := os.WriteFile(filepath.Join(root, id+DoorReadSuffix), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	live := liveOwners(DoorWho{As: "devopsy-live", Project: "live"}, DoorWho{As: "devopsy-quiet", Project: "quiet"}, DoorWho{As: "devopsy-held", Project: "held"})
	g.FlushDoorTurns(root, live, stampTest, "", time.Time{})
	for id, kept := range map[string]bool{"live": true, "gone": false, "former": false} {
		if _, err := os.Stat(filepath.Join(root, id+DoorReadSuffix)); (err == nil) != kept {
			t.Errorf("%s's read lock kept %v, want %v", id, err == nil, kept)
		}
	}
	var counts []string
	for _, l := range logLinesAt(t, g.Path) {
		if l.Count > 0 {
			counts = append(counts, l.Project)
		}
	}
	if strings.Join(counts, " ") != "live gone" && strings.Join(counts, " ") != "gone live" {
		t.Errorf("the counts written: %q, want live's and gone's", counts)
	}
	if _, err := os.Stat(filepath.Join(root, "gone")); !os.IsNotExist(err) {
		t.Errorf("a user gone, its directory kept: %v", err)
	}
	for _, kept := range []string{"live", "quiet", "held"} {
		if _, err := os.Stat(filepath.Join(root, kept)); err != nil {
			t.Errorf("%s's directory: %v", kept, err)
		}
	}
	// live's count written, not yet read back: left out of the pending as written.
	ps := DoorPendingLines(root, nil, nil)
	if len(ps) != 1 || ps[0].Line.Project != "held" || ps[0].State != PendingDue {
		t.Errorf("pending after the flush: %+v", ps)
	}
}

// Fate's rule, line by line as turns would land them (each written line read back): a sync's
// key written past any number of facts, up to its own total; a flood of one counted key costing
// one place, the next fact written in full; past 64 over keys, a fact counted by its kind and
// verb alone behind one not-written line, whatever names filled the 64.
func TestDoorFate(t *testing.T) {
	t.Parallel()
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	now := time.Now()
	st := &DoorState{Hour: now.UTC().Format(HourFormat)}
	caps := DoorCapsOf(0)
	land := func(l Line) (Fate, Line) {
		l.As, l.Project, l.T = who.As, who.Project, Time(now)
		f, turn := st.Fate(l, caps, who)
		switch f {
		case FateWritten:
			st.read(l)
		case FateOver:
			turn.T = l.T
			st.read(turn)
		default:
			st.count(turn, l.T)
		}
		return f, turn
	}
	refused := Line{Kind: KindDoorRefused, Phase: PhaseNote, Env: "shop/prod", Asked: "up"}
	for i := range 13000 {
		if f, _ := land(refused); (i == 0) != (f == FateWritten) {
			t.Fatalf("refusal %d: %v", i, f)
		}
	}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up"}
	if f, _ := land(up); f != FateWritten {
		t.Errorf("a fact after 13,000 refusals: %v", f)
	}
	// Fill the facts' total with lines over many environments, then 64 over keys and one more.
	for i := 0; st.sort(SortFacts).Total < caps.Total; i++ {
		l := up
		l.Env = "shop/e" + strconv.Itoa(i)
		land(l)
	}
	key := Line{Kind: KindSyncKeyAdded, Phase: PhaseEnd, Env: "shop/prod", Key: "SHA256:x"}
	if f, _ := land(key); f != FateWritten {
		t.Errorf("a sync's key past the facts' total: %v", f)
	}
	// Past a cap, an over key a verb on its environment; past 64 of them, by kind and verb
	// alone, whatever names filled the 64.
	st, caps = &DoorState{Hour: st.Hour}, DoorCaps{Total: 1000, Cap: 1, Keys: 30}
	land(up)
	for i := range 64 {
		l := up
		l.Verb = "v" + strconv.Itoa(i)
		if f, _ := land(l); f != FateOver {
			t.Fatalf("over key %d: %v", i, f)
		}
	}
	for i, want := range []Fate{FateOver, FateCounted} {
		l := up
		l.Verb = "v99"
		if f, turn := land(l); f != want || turn.Kind != KindNotWritten || turn.Env != "" || turn.Verb != "v99" {
			t.Errorf("past 64 over keys, line %d: %v %+v", i, f, turn)
		}
	}
}

// flockTurn has one door's turn of l under the lock file beside state, taken as a door takes it
// (its own open, flock, let go by close), so turns in parallel goroutines wait for each other as
// doors in parallel processes do.
func flockTurn(t *testing.T, g Log, state string, who DoorWho, caps DoorCaps, l Line) Fate {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Error(err)
		return FateWritten
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(state), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Error(err)
		return FateWritten
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Error(err)
	}
	fate, err := g.DoorTurn(state, who, caps, &l, DoorGaveUpLine(who), DoorFlushMax, func() { f.Close() })
	if err != nil {
		t.Error(err)
	}
	return fate
}

// Many doors of one project at once write a cap key's lines up to its cap and no more, one
// not-written line standing for the rest: each turn reads what the one before it appended, under
// the project's lock.
func TestDoorTurnsAtOnceKeepTheCap(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCapsOf(0)
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	g.test = &turnHooks{noSync: true}
	var wg sync.WaitGroup
	for range 3 * caps.Cap {
		wg.Go(func() { flockTurn(t, g, state, who, caps, up) })
	}
	wg.Wait()
	var ups, over int
	for _, l := range logLinesAt(t, g.Path) {
		switch l.Kind {
		case KindCompose:
			ups++
		case KindNotWritten:
			over++
		}
	}
	if ups != caps.Cap || over != 1 {
		t.Errorf("%d doors at once wrote %d lines of one key and %d not-written, want %d and 1", 3*caps.Cap, ups, over, caps.Cap)
	}
}

// A rotation between two turns loses no line of the project's: the next turn reads the rest of
// the rotated file, by its inode, then the new one from its start.
func TestDoorTurnReadsAcrossARotation(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 100, Cap: 2, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	rotate := func() {
		if err := os.Rename(g.Path, g.Path+".1"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	doorTurns(t, g, state, who, caps, up)
	rotate()
	if f := doorTurns(t, g, state, who, caps, up, up); f[0] != FateWritten || f[1] != FateOver {
		t.Errorf("across a rotation: %v, want the cap's last written and the next over it", fateNames(f))
	}
}

// A turn reads 4 MiB of the log at most since the last: past that the rest is skipped, the next
// read starting at the log's end as this one found it, the project's last line (right after the
// last read) still read.
func TestDoorTurnReadsFourMiBAtMost(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 100, Cap: 2, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, caps, up)
	// Another project's lines, past 4 MiB.
	other := Line{T: Time(time.Now()), Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: "devopsy-blog", Project: "00000000000000bb", Msg: strings.Repeat("x", 900)}
	b, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(g.Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n <= doorReadMax; n += len(b) + 1 {
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	fi, err := os.Stat(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	if f := doorTurns(t, g, state, who, caps, up); f[0] != FateWritten {
		t.Errorf("past 4 MiB: %v", fateNames(f))
	}
	if st := ReadDoorState(state); st.Read.Offset != fi.Size() {
		t.Errorf("the next read starts at %d, want the log's end as the turn found it, %d", st.Read.Offset, fi.Size())
	}
	if f := doorTurns(t, g, state, who, caps, up); f[0] != FateOver {
		t.Errorf("the project's line after the skip not read: %v", fateNames(f))
	}
}

// A door stopped across the hour, inside its turn and holding the lock, writes its one late line
// with its turn's time: the next turn counts it in its own hour, and the new hour's caps start
// whole.
func TestDoorTurnStoppedAcrossTheHour(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	hour := time.Now().UTC().Truncate(time.Hour)
	clock := hour.Add(-time.Second)
	g.test = &turnHooks{clock: func() time.Time { return clock }, endAt: func(step string) bool {
		if step == "state" && clock.Before(hour) {
			// Stopped past its state, resumed in the next hour, its clock read already.
			clock = hour.Add(time.Minute)
		}
		return false
	}}
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 100, Cap: 1, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	if f := doorTurns(t, g, state, who, caps, up, up, up); strings.Join(fateNames(f), " ") != "written written over" {
		t.Errorf("a late line, then the new hour: %v, want written written over", fateNames(f))
	}
	ls := logLinesAt(t, g.Path)
	if when, _ := ls[0].When(); !when.Before(hour) {
		t.Errorf("the late line's time %s, want its turn's, before %s", ls[0].T, hour)
	}
}

// A sweep past its time stops, having flushed the state that owed the longest, and leaves the
// rest to the next one.
func TestFlushDoorTurnsStopsOldestFirst(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	for i, id := range []string{"newer", "oldest", "older"} {
		who := DoorWho{As: "devopsy-" + id, Project: id}
		state := filepath.Join(root, id, "state")
		exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: id}
		doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec)
		st := ReadDoorState(state)
		st.Hour = time.Date(2000, 1, 1, [...]int{5, 1, 3}[i], 0, 0, 0, time.UTC).Format(HourFormat)
		for _, e := range st.Counts {
			e.Hour = st.Hour
		}
		if err := st.write(state); err != nil {
			t.Fatal(err)
		}
	}
	all := liveOwners(DoorWho{As: "devopsy-newer", Project: "newer"}, DoorWho{As: "devopsy-oldest", Project: "oldest"}, DoorWho{As: "devopsy-older", Project: "older"})
	g.FlushDoorTurns(root, all, stampTest, "", time.Now().Add(-time.Second))
	var flushed []string
	for _, l := range logLinesAt(t, g.Path) {
		if l.Count > 0 {
			flushed = append(flushed, l.Project)
		}
	}
	if strings.Join(flushed, " ") != "oldest" {
		t.Errorf("a sweep past its time flushed %q, want the oldest alone", flushed)
	}
}

// markIn leaves the mark of a wait for a project's turn that ran out in dir, as doorLines.take
// does.
func markIn(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, DoorGaveUp), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The flush writes a project's mark as the one lock-gave-up it stands for, the owner's, under
// its caps, at the project's level, under the flush's login and naming no process, a stamp's
// pid dropped, whether the owner is live (named by owners) or gone (its state's last owner),
// and removes the mark.
func TestFlushWritesAMarkAsItsOwners(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		dir := filepath.Join(root, who.Project)
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		gaveUp := DoorGaveUpLine(who)
		gaveUp.Env = "shop/"
		if _, err := g.DoorTurn(filepath.Join(dir, "state"), who, DoorCapsOf(0), &up, gaveUp, DoorFlushMax, func() {}); err != nil {
			t.Fatal(err)
		}
		markIn(t, dir)
		owners := liveOwners()
		if live {
			owners = func(string) (DoorOwner, bool) { return DoorOwner{Who: who, Caps: DoorCapsOf(0), Level: "shop/"}, true }
		}
		g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
		ls := logLinesAt(t, g.Path)[1:]
		if len(ls) != 1 || ls[0].Kind != KindLockGaveUp || ls[0].Lock != LockActivity || ls[0].As != who.As || ls[0].Project != who.Project ||
			ls[0].Env != "shop/" || ls[0].User != "deploy" || ls[0].Pid != 0 {
			t.Errorf("live %v: the flush wrote %+v, want the mark's lock-gave-up, the project's, under the flush's login and no pid", live, ls)
		}
		if hasMark(dir) {
			t.Errorf("live %v: the mark kept after the flush wrote its line", live)
		}
	}
}

// A mark in a directory with no state (a project's first turn's wait ran out) is its owner's as
// the live users' list names it: the flush writes its line as the project's, never with no as,
// which would read as the deploy user's, and counts none of the deploy user's lines as the
// project's. A directory no owner names and no state names is never turned, only removed.
func TestFlushOfAMarkWithNoState(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	dir := filepath.Join(root, who.Project)
	// The deploy user's own lines of this hour, none of them the project's.
	const own = 5
	for range own {
		if !g.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", User: "deploy"}) {
			t.Fatal("the deploy user's line")
		}
	}
	markIn(t, dir)
	unknown := filepath.Join(root, "00000000000000bb")
	markIn(t, unknown)
	g.FlushDoorTurns(root, liveOwners(who), stampTest, "", time.Time{})
	ls := logLinesAt(t, g.Path)[own:]
	if len(ls) != 1 || ls[0].Kind != KindLockGaveUp || ls[0].As != who.As || ls[0].Project != who.Project {
		t.Errorf("the flush wrote %+v, want the project's lock-gave-up alone", ls)
	}
	if _, err := os.Stat(unknown); !os.IsNotExist(err) {
		t.Errorf("a directory no owner names kept: %v", err)
	}
	// The project's first fact after it: written, the deploy user's lines having spent none of
	// its places.
	caps := DoorCaps{Total: own, Cap: own, Keys: 1}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	if f := doorTurns(t, g, filepath.Join(dir, "state"), who, caps, up); f[0] != FateWritten {
		t.Errorf("the project's first fact of the hour: %v, want written", fateNames(f))
	}
}

// A turn that writes its project's mark decides its own line over the mark's, on one tally of
// the turn's: the two never pass a total together.
func TestAMarksTurnKeepsTheTotal(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 2, Cap: 2, Keys: 1}
	fact := func(env string) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: env, Verb: "up", As: who.As, Project: who.Project}
	}
	doorTurns(t, g, state, who, caps, fact("shop/prod"))
	markIn(t, filepath.Dir(state))
	doorTurns(t, g, state, who, caps, fact("shop/dev"))
	written := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind != KindNotWritten {
			written++
		}
	}
	if written > caps.Total {
		t.Errorf("%d lines written in the hour, past the total of %d", written, caps.Total)
	}
	// The state spends only what the log held when the turn read it: the first turn's line.
	if st := ReadDoorState(state); st.Sorts[SortFacts].Total != 1 {
		t.Errorf("the state's total %d, want 1: a turn's tally is never saved", st.Sorts[SortFacts].Total)
	}
}

// A turn that fails counts its own line unwritten, a counted one too, and leaves its project's
// sign, which no line of another's removes (another project's turn, the deploy user's), and
// which a turn of its own whose state went through removes once the log is shown to take a
// write: a counted line's, with no line to write, by the log opening on a disk with room.
func TestDoorSignOutlivesOthersLines(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	shop := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	blog := DoorWho{As: "devopsy-blog", Project: "00000000000000bb"}
	shopState := filepath.Join(root, shop.Project, "state")
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Service: "web", As: shop.As, Project: shop.Project}
	doorTurns(t, g, shopState, shop, DoorCapsOf(0), exec)
	// shop's directory takes no file: its state cannot be replaced.
	dir := filepath.Dir(shopState)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	// A line only counted, its state's write failing.
	if _, err := g.DoorTurn(shopState, shop, DoorCapsOf(0), &exec, DoorGaveUpLine(shop), DoorFlushMax, func() {}); err == nil {
		t.Fatal("a turn whose state cannot be written went through")
	}
	if UnwrittenCount(g.Unwritten) == 0 {
		t.Error("a counted line lost with its state's write not counted unwritten")
	}
	signed := func() bool { return slices.Contains(DoorSigns(root), shop.Project) }
	if !signed() {
		t.Fatal("no sign of the project's line not taken")
	}
	// Another project's line and the deploy user's own go through.
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: blog.As, Project: blog.Project}
	doorTurns(t, g, filepath.Join(root, blog.Project, "state"), blog, DoorCapsOf(0), up)
	if !g.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", User: "deploy"}) {
		t.Fatal("the deploy user's line")
	}
	if !signed() {
		t.Error("the project's sign gone with others' lines, its state still unwritable")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Its own turn that only counts, with the log opening on a disk with room.
	doorTurns(t, g, shopState, shop, DoorCapsOf(0), exec)
	if signed() {
		t.Error("the sign kept after a counted line's turn whose state went through and whose log takes writes")
	}
}

// The door's turns' directory takes a file while it has room (DoorTakesFiles): --server-info
// says W0016 for one that does not, which no sign can record.
func TestDoorTakesFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := DoorTakesFiles(dir); err != nil {
		t.Fatal(err)
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Errorf("the probe left %d files", len(des))
	}
	if DoorTakesFiles(filepath.Join(dir, "none")) == nil {
		t.Error("a directory that is not there takes files")
	}
}

// An owed count a turn wrote is marked with the log's file it went to, never written again: a
// read that follows that file pays it when it finds its line, and a read that no longer can (the
// log rotated twice since) counts it as paid; --activity's pending rows leave it out whatever
// window it read.
func TestOwedCountWrittenOnceAcrossRotations(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	root := filepath.Dir(filepath.Dir(state))
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if ps := DoorPendingLines(root, nil, nil); len(ps) != 0 {
		t.Errorf("a count written shown as not yet written: %+v", ps)
	}
	rotate := func() {
		if _, err := os.Stat(g.Path + ".1"); err == nil {
			if err := os.Rename(g.Path+".1", g.Path+".2"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(g.Path, g.Path+".1"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rotate()
	rotate()
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	counts := 0
	for _, p := range []string{g.Path + ".2", g.Path + ".1", g.Path} {
		for _, l := range logLinesAt(t, p) {
			if l.Count > 0 {
				counts++
			}
		}
	}
	if counts != 1 {
		t.Errorf("the hour's count written %d times across two rotations, want once", counts)
	}
	if st := ReadDoorState(state); len(st.Owed) != 0 {
		t.Errorf("still owed once its file is no longer followed: %+v", st.Owed)
	}
}

// A turn leaves in its project's directory only its lock, its state and a mark: what a door
// ended inside its state's write left (its one temporary file) is written over by the next turn.
func TestATurnLeavesOnlyItsFiles(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	// A door ended between its state's temporary file and its rename.
	if err := os.WriteFile(filepath.Join(filepath.Dir(state), doorStateTemp), []byte(`{"hour":"2000-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	des, err := os.ReadDir(filepath.Dir(state))
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		if n := de.Name(); n != "lock" && n != "state" && n != DoorGaveUp {
			t.Errorf("left in the project's directory after a turn: %s", n)
		}
	}
}

// A lock the flush lets go is free at once, whatever the process forks meanwhile: it goes through
// pathlock, its unlock before its close.
func TestFlushLetsItsLocksGoBesideForks(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	dir := filepath.Dir(state)
	who := DoorWho{As: "devopsy-shop", Project: filepath.Base(dir)}
	doorTurns(t, g, state, who, DoorCapsOf(0), Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project})
	forking(t)
	held := 0
	for range 200 {
		// A mark, so that the flush takes the directory's lock.
		markIn(t, dir)
		g.FlushDoorTurns(filepath.Dir(dir), liveOwners(who), stampTest, "", time.Time{})
		if !lockFree(t, filepath.Join(dir, "lock")) {
			held++
		}
	}
	if held > 0 {
		t.Errorf("the lock was still held right after %d of 200 flushes", held)
	}
}

// A count's line of the door's reads back under the name its state owes it under, whatever
// the lengths its project chose (a service's name, an environment's, a release's): a count
// whose line lost a key field to Encode's cut would never be paid, and be appended again by
// every turn. It holds only because a count's line leaves off what the door fills its first
// line with (op, user, pid, boot) and so is the shorter of the two; this keeps it true when a
// field is added to either.
func TestACountsLineReadsBackAsOwed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC)
	hour, last := now.Format(HourFormat), Time(now)
	const boot = "0f0e0d0c-0b0a-0908-0706-050403020100"
	for _, user := range []string{"d", "devopsy"} {
		for _, pid := range []int{7, 4194304} {
			for _, env := range []int{9, MaxDoorEnv} {
				for _, rel := range []int{0, 255} {
					for svc := 0; svc <= 900; svc++ {
						for _, count := range []int{1, 1000000} {
							l := Line{Kind: KindCompose, Phase: PhaseExec, Env: strings.Repeat("e", env-5) + "/prod", Verb: "exec",
								Service: strings.Repeat("s", svc), Release: strings.Repeat("r", rel), TTY: true,
								As: "devopsy-shop", Project: "00000000000000aa", Op: "1764597611.3fa2c1", User: user, Pid: pid, Boot: boot}
							b, err := Encode(l, now, MaxDoorLine)
							if err != nil {
								t.Fatal(err)
							}
							var cut Line
							if err := json.Unmarshal(b, &cut); err != nil {
								t.Fatal(err)
							}
							key, _ := countedKey(cut)
							e := &countEntry{Line: key, Hour: hour, Count: count, Last: last}
							cb, err := Encode(e.countLine(), now, MaxDoorLine)
							if err != nil {
								t.Fatal(err)
							}
							var back Line
							if err := json.Unmarshal(cb, &back); err != nil {
								t.Fatal(err)
							}
							if owedName(back) != countKey(key)+" "+hour || back.Count != count || back.Last != last {
								t.Fatalf("user %q, pid %d, env %d, release %d, service %d, count %d: the count's line reads back as another's:\n%s", user, pid, env, rel, svc, count, cb)
							}
						}
					}
				}
			}
		}
	}
}

// owedCount leaves who's state under root owing one count of a past hour (two execs past the
// first), as its next turn finds it, and gives the state's file.
func owedCount(t *testing.T, g Log, root string, who DoorWho) string {
	t.Helper()
	state := filepath.Join(root, who.Project, "state")
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	return state
}

// countLines are the counts' lines among the logs at paths, as the reader reads them.
func countLines(t *testing.T, paths ...string) []Line {
	t.Helper()
	var counts []Line
	for _, p := range paths {
		for _, l := range logLinesAt(t, p) {
			if l.Count > 0 {
				counts = append(counts, l)
			}
		}
	}
	return counts
}

// endedAt is g with its turns ended after step, as a door killed there.
func endedAt(g Log, step string) Log {
	g.test = &turnHooks{endAt: func(s string) bool { return s == step }, noSync: true}
	return g
}

// rotateLog rotates the log at path as logrotate does with no compression: path.1 to path.2,
// path to path.1, and a new, empty log.
func rotateLog(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + ".1"); err == nil {
		if err := os.Rename(path+".1", path+".2"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// flushTurn is a flush's turn of who's state at state, with no line of its own.
func flushTurn(t *testing.T, g Log, state string, who DoorWho) error {
	t.Helper()
	_, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {})
	return err
}

// A door ended after each step of a turn that writes an owed count leaves the count in its
// state, or its line in the log, or both, never neither, and the next turn writes it once: ended
// before its write, the count is still owed and written then; inside it, its line is cut short
// and written whole then; after it, the line is in the log, still owed, and the next read pays
// it.
func TestOwedCountOutlivesADoorEndedAtAnyStep(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"state", "open", "cut", "written", "append"} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := owedCount(t, g, root, who)
		if _, err := endedAt(g, step).DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			t.Fatal(err)
		}
		written, owed := len(countLines(t, g.Path)), len(ReadDoorState(state).Owed)
		if written+owed == 0 {
			t.Errorf("ended at %s: the count neither in the log nor owed", step)
		}
		// The project's next request.
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		doorTurns(t, g, state, who, DoorCapsOf(0), up)
		counts := countLines(t, g.Path)
		if len(counts) != 1 || counts[0].Count != 2 {
			t.Errorf("ended at %s: %d count lines once the next turn went, want the one of 2", step, len(counts))
		}
		if n := len(ReadDoorState(state).Owed); n != 0 {
			t.Errorf("ended at %s: %d counts still owed once the next turn went", step, n)
		}
	}
}

// A count's own turn takes it off its state once its write is checked: a later read that cannot
// reach its line (two rotations, 4 MiB of others' lines, the log's file's inode number given to
// a later log) finds nothing owed and writes nothing again.
func TestOwedCountTakenOffByItsOwnTurn(t *testing.T) {
	t.Parallel()
	for _, past := range []string{"two rotations", "4 MiB", "an inode given again"} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := owedCount(t, g, root, who)
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
		if n := len(ReadDoorState(state).Owed); n != 0 {
			t.Fatalf("%s: %d counts owed once their own turn wrote them", past, n)
		}
		other := Log{Path: g.Path, Max: MaxDoorLine}
		others := func(n int) {
			for range n {
				if !other.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: "devopsy-blog", Project: "00000000000000bb"}) {
					t.Fatal("another project's line")
				}
			}
		}
		switch past {
		case "two rotations":
			rotateLog(t, g.Path)
			rotateLog(t, g.Path)
		case "4 MiB":
			// Another project's lines past 4 MiB, written as they land.
			l := Line{T: Time(time.Now()), Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: "devopsy-blog", Project: "00000000000000bb", Msg: strings.Repeat("x", 900)}
			b, err := json.Marshal(l)
			if err != nil {
				t.Fatal(err)
			}
			b = append(b, '\n')
			f, err := os.OpenFile(g.Path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(bytes.Repeat(b, doorReadMax/len(b)+2)); err != nil {
				t.Fatal(err)
			}
			f.Close()
		default:
			// The log made anew, longer than where the last read ended, its state's read named
			// by the new file's inode number as a reuse leaves it.
			if err := os.Rename(g.Path, g.Path+".2"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			others(20)
			f, err := os.Open(g.Path)
			if err != nil {
				t.Fatal(err)
			}
			st := ReadDoorState(state)
			st.Read.Ino = inoOf(f)
			f.Close()
			if err := st.write(state); err != nil {
				t.Fatal(err)
			}
		}
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
		if n := len(countLines(t, g.Path+".2", g.Path+".1", g.Path)); n != 1 {
			t.Errorf("%s: the count written %d times, want once", past, n)
		}
	}
}

// What 108 accepts, kept so that a change of it is seen: a door ended after its write and before
// its state's second, then two rotations with no turn of its project's, has its count written a
// second time by the next turn, by the same key, hour, count and last, and no more.
func TestOwedCountWrittenTwiceOnlyPastAnEndedTurnAndTwoRotations(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	if err := flushTurn(t, endedAt(g, "written"), state, who); err != nil {
		t.Fatal(err)
	}
	rotateLog(t, g.Path)
	rotateLog(t, g.Path)
	for range 2 {
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
	}
	counts := countLines(t, g.Path+".2", g.Path+".1", g.Path)
	if len(counts) != 2 || counts[0].Count != counts[1].Count || counts[0].Last != counts[1].Last || owedName(counts[0]) != owedName(counts[1]) {
		t.Errorf("the count past an ended turn and two rotations: %+v, want the same line twice", counts)
	}
}

// A state that refuses its second write keeps its counts owed with their lines written: the next
// read finds the lines and pays them, and nothing is written again.
func TestOwedCountPaidByTheNextReadWhenTheSecondWriteFails(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	dir := filepath.Dir(state)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	refused := g
	refused.test = &turnHooks{noSync: true, endAt: func(step string) bool {
		if step == "written" {
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Error(err)
			}
		}
		return false
	}}
	if err := flushTurn(t, refused, state, who); err != nil {
		t.Fatal(err)
	}
	if n := len(ReadDoorState(state).Owed); n != 1 {
		t.Fatalf("%d counts owed after a second write refused, want the one", n)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := flushTurn(t, g, state, who); err != nil {
		t.Fatal(err)
	}
	if n, owed := len(countLines(t, g.Path)), len(ReadDoorState(state).Owed); n != 1 || owed != 0 {
		t.Errorf("after the next read: %d count lines and %d owed, want one and none", n, owed)
	}
}

// A flush turns a state that owes, its owner's whether live (the users' list names it) or gone
// (its state's last owner), and writes its counts once: a gone user's directory is removed in
// that flush, with nothing owed.
func TestFlushWritesWhatAnEndedTurnLeftOwed(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := owedCount(t, g, root, who)
		if err := flushTurn(t, endedAt(g, "state"), state, who); err != nil {
			t.Fatal(err)
		}
		owners := liveOwners()
		if live {
			owners = liveOwners(who)
		}
		g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
		if n := len(countLines(t, g.Path)); n != 1 {
			t.Errorf("live %v: %d count lines after the flush, want one", live, n)
		}
		_, err := os.Stat(filepath.Dir(state))
		switch {
		case live && err != nil:
			t.Errorf("a live user's directory: %v", err)
		case live && len(ReadDoorState(state).Owed) != 0:
			t.Error("a live user's count still owed after the flush wrote it")
		case !live && !os.IsNotExist(err):
			t.Errorf("a gone user's directory kept after the flush wrote what it owed: %v", err)
		}
	}
}

// A turn's write that lands in no file the log's path names is no line written: its own line
// counted unwritten and alone, its counts still owed and its mark still there. Rotated once under
// it, its lines are in the rotated file, where the next read pays its counts; rotated twice (the
// first compressed and removed) or its path gone, they are nowhere and the next turn writes them.
func TestDoorTurnsLineLandsInAFileOfTheLogs(t *testing.T) {
	t.Parallel()
	for _, under := range []string{"one rotation", "two rotations", "path gone"} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := owedCount(t, g, root, who)
		markIn(t, filepath.Dir(state))
		stopped := g
		stopped.test = &turnHooks{noSync: true, endAt: func(step string) bool {
			if step != "open" {
				return false
			}
			switch under {
			case "one rotation":
				rotateLog(t, g.Path)
			case "two rotations":
				// As logrotate's compress and delaycompress: the file rotated before the last
				// compressed and removed (its lines kept under another name).
				rotateLog(t, g.Path)
				old, err := os.ReadFile(g.Path + ".1")
				if err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(g.Path+".3", old, 0o600); err != nil {
					t.Error(err)
				}
				if err := os.Remove(g.Path + ".1"); err != nil {
					t.Error(err)
				}
				rotateLog(t, g.Path)
			default:
				if err := os.Remove(g.Path); err != nil {
					t.Error(err)
				}
			}
			return false
		}}
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		if _, err := stopped.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {}); !errors.Is(err, errNotInTheLog) {
			t.Errorf("%s: the turn's error: %v, want its lines in no file of the log's", under, err)
		}
		if n := UnwrittenCount(g.Unwritten); n != 1 {
			t.Errorf("%s: %d counted unwritten, want the turn's own line alone", under, n)
		}
		if n := len(ReadDoorState(state).Owed); n != 1 {
			t.Errorf("%s: %d counts owed after a write not taken, want the one", under, n)
		}
		if !hasMark(filepath.Dir(state)) {
			t.Errorf("%s: the mark removed by a write not taken", under)
		}
		if under == "path gone" {
			if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
		if n := len(countLines(t, g.Path+".3", g.Path+".2", g.Path+".1", g.Path)); n != 1 {
			t.Errorf("%s: the count written %d times in the log's files, want once", under, n)
		}
	}
}

// shortFile takes half of every write, with no error, as a file on a disk that filled does.
type shortFile struct{ *os.File }

func (f shortFile) Write(b []byte) (int, error) { return f.File.Write(b[:len(b)/2]) }

// A write that took fewer bytes than it was given confirms nothing.
func TestDoorTurnsShortWriteIsNoLine(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	f, err := os.OpenFile(g.Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := g.wrote(shortFile{f}, []byte("{\"t\":\"x\"}\n")); !errors.Is(err, errNotInTheLog) {
		t.Errorf("a short write: %v, want its lines not taken", err)
	}
	if err := g.wrote(f, []byte("{\"t\":\"x\"}\n")); err != nil {
		t.Errorf("a whole write to the log's own file: %v", err)
	}
}

// A line whose count's line would not hold its key (a service's name just short enough for the
// first line at the door's cap) is no counted line: written each time, and no count made that no
// read could pay.
func TestALineWhoseCountWouldNotHoldItsKeyIsWrittenEachTime(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	exec := func(n int) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Service: strings.Repeat("a", n), As: who.As, Project: who.Project,
			User: "devopsy", Pid: 123456, Boot: "0f0e0d0c-0b0a-4908-8706-050403020100"}
	}
	// The longest name the door's cap keeps in the line.
	n := MaxDoorLine
	for ; n > 0; n-- {
		cut, err := g.encoded(exec(n), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if cut.Service != "" {
			break
		}
	}
	l := exec(n)
	if fates := strings.Join(fateNames(doorTurns(t, g, state, who, DoorCapsOf(0), l, l, l)), " "); fates != "written written written" {
		t.Errorf("the execs' fates: %s, want each written", fates)
	}
	ls := logLinesAt(t, g.Path)
	if len(ls) != 3 {
		t.Errorf("%d lines in the log, want the three", len(ls))
	}
	for _, w := range ls {
		if w.Service != l.Service {
			t.Errorf("a line's service %d bytes of %d", len(w.Service), n)
		}
	}
	if st := ReadDoorState(state); len(st.Counts)+len(st.Owed) != 0 {
		t.Errorf("a count made of a key its count's line would not hold: %+v %+v", st.Counts, st.Owed)
	}
}

// A count's line fits: every over key, of every kind, its env at MaxDoorEnv and its whose at
// their longest, is a key the door counts, and by a property over a line's fields, a key the door
// makes is one whose count's line, its count at its longest, a read pays.
func TestDoorKeysCountsLinesFit(t *testing.T) {
	t.Parallel()
	env := strings.Repeat("e", MaxDoorEnv)
	for _, k := range Kinds {
		l := Line{Kind: k.Name, Phase: k.Phase, Verb: "export", What: "registry-login", As: strings.Repeat("u", 32), Project: "0123456789abcdef"}
		for _, claim := range []bool{false, true} {
			l.Claim = claim
			if _, ok := doorKey(overKey(l, env)); !ok {
				t.Errorf("the over key of %s (claim %v) does not fit its count's line", k.Name, claim)
			}
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	words := func() string { return strings.Repeat("x", r.IntN(1200)) }
	for range 300 {
		l := Line{Kind: KindCompose, Phase: PhaseExec, Verb: "exec", Env: words(), Release: words(), Service: words(), By: words(), As: words(), Project: words()}
		key, ok := doorKey(l)
		if !ok {
			continue
		}
		st := &DoorState{Owed: map[string]*countEntry{}}
		e := &countEntry{Line: key, Hour: doorKeyHour, Count: 1 << 40, Last: doorKeyLast}
		name := countKey(key) + " " + doorKeyHour
		st.Owed[name] = e
		back, ok := encodedBack(e.countLine(), MaxDoorLine)
		if paid, pays := st.paidBy(back); !ok || !pays || paid != name {
			t.Fatalf("a key the door made whose count's line no read pays: %+v", key)
		}
	}
}

// An owed count no read would pay (a state from before its key had to fit) is dropped, counted
// unwritten and never appended.
func TestOwedCountNoReadWouldPayIsDropped(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	key := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Service: strings.Repeat("a", 2000), As: who.As, Project: who.Project}
	st := &DoorState{Who: who, Hour: time.Now().UTC().Format(HourFormat), Owed: map[string]*countEntry{}}
	st.Owed[countKey(key)+" 2000-01-01T00:00:00Z"] = &countEntry{Line: key, Hour: "2000-01-01T00:00:00Z", Count: 5, Last: doorKeyLast}
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	if err := flushTurn(t, g, state, who); err != nil {
		t.Fatal(err)
	}
	if n := len(countLines(t, g.Path)); n != 0 {
		t.Errorf("%d count lines appended that no read pays", n)
	}
	if n := len(ReadDoorState(state).Owed); n != 0 {
		t.Errorf("%d counts still owed", n)
	}
	if n := UnwrittenCount(g.Unwritten); n != 1 {
		t.Errorf("%d counted unwritten, want the one dropped", n)
	}
}

// A project's sign says W0016 only while something keeps its lines from the log: the flush ends
// a live user's once its state and the log take writes, quiet or not, its directory never made
// or there, and keeps it while the log does not open or its state takes no write; a sign that no
// live user and no directory holds is removed.
func TestFlushEndsASignOnceItsCauseIsGone(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	fresh := DoorWho{As: "devopsy-new", Project: "00000000000000dd"}
	state := filepath.Join(root, who.Project, "state")
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	sign := func(w DoorWho) {
		if err := os.WriteFile(filepath.Join(root, w.Project+DoorSignSuffix), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signed := func(name string) bool { return slices.Contains(DoorSigns(root), name) }
	// A live user's sign, its state quiet; a live user's whose directory was never made; a gone
	// user's with no directory.
	sign(who)
	sign(fresh)
	gone := filepath.Join(root, "00000000000000cc"+DoorSignSuffix)
	if err := os.WriteFile(gone, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owners := liveOwners(who, fresh)
	// The log refusing: the live users' signs kept, the gone one's removed.
	if err := os.Chmod(g.Path, 0o400); err != nil {
		t.Fatal(err)
	}
	g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
	if !signed(who.Project) || !signed(fresh.Project) {
		t.Errorf("a live user's sign ended while the log does not open: %q", DoorSigns(root))
	}
	if signed("00000000000000cc") {
		t.Error("the sign of a user gone, with no directory, outlives the flush")
	}
	if err := os.Chmod(g.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Its state taking no write: kept.
	dir := filepath.Dir(state)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
	if !signed(who.Project) {
		t.Error("a sign ended while its state takes no write")
	}
	if signed(fresh.Project) {
		t.Error("the sign of a live user whose directory was never made outlives the flush, the log taking writes")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
	if signed(who.Project) {
		t.Error("the sign of a live user who does not ask again outlives its cause and the flush")
	}
	if n := len(logLinesAt(t, g.Path)); n != 1 {
		t.Errorf("the flush's probes wrote lines: %d in the log, want the one", n)
	}
}

// Whose a directory is, is said once (DoorOwnerOf) for the flush, the pending rows and W0016's
// names: what owners names, else its state's last owner, else nobody's, whose mark is no row.
func TestDoorOwnerOfADirectory(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	live := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	was := DoorWho{As: "devopsy-blog", Project: "00000000000000bb"}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: was.As, Project: was.Project}
	doorTurns(t, g, filepath.Join(root, was.Project, "state"), was, DoorCapsOf(0), up)
	markIn(t, filepath.Join(root, live.Project))
	markIn(t, filepath.Join(root, "00000000000000cc"))
	owners := liveOwners(live)
	for name, want := range map[string]string{live.Project: live.As, was.Project: was.As, "00000000000000cc": ""} {
		o, _, known := DoorOwnerOf(root, name, owners)
		if o.Who.As != want || known != (want != "") {
			t.Errorf("%s's owner: %+v (known %v), want %q", name, o.Who, known, want)
		}
	}
	ps := DoorPendingLines(root, owners, nil)
	if len(ps) != 1 || ps[0].Line.As != live.As || ps[0].Line.Project != live.Project {
		t.Errorf("the pending rows of a mark with no state: %+v, want its owner's alone", ps)
	}
}

// --activity leaves out a pending count whose line its read holds: owed and written both, its
// door ended between its write and the state's second.
func TestPendingLeavesOutACountItsReadHolds(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	if err := flushTurn(t, endedAt(g, "written"), state, who); err != nil {
		t.Fatal(err)
	}
	if n := len(DoorPendingLines(root, liveOwners(who), nil)); n != 1 {
		t.Fatalf("%d pending with no read, want the count owed", n)
	}
	read, _, err := ReadOn(g.Path, Position{})
	if err != nil {
		t.Fatal(err)
	}
	if ps := DoorPendingLines(root, liveOwners(who), read); len(ps) != 0 {
		t.Errorf("a count whose line the read holds shown as pending: %+v", ps)
	}
}

// A drop's flush has its user as gone: its last counts written as its own, and its directory and
// its sign removed in that flush.
func TestFlushOfAUserGoneRemovesItsDirectoryAndSign(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	if err := os.WriteFile(filepath.Join(root, who.Project+DoorSignSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owners := func(name string) (DoorOwner, bool) {
		return DoorOwner{Who: who, Caps: DoorCapsOf(0), Level: "shop/", Gone: true}, name == who.Project
	}
	g.FlushDoorTurns(root, owners, stampTest, who.Project, time.Time{})
	if counts := countLines(t, g.Path); len(counts) != 1 || counts[0].As != who.As {
		t.Errorf("the gone user's count: %+v, want its one line as its own", counts)
	}
	if _, err := os.Stat(filepath.Dir(state)); !os.IsNotExist(err) {
		t.Errorf("the gone user's directory kept: %v", err)
	}
	if signs := DoorSigns(root); len(signs) != 0 {
		t.Errorf("the gone user's sign kept: %q", signs)
	}
}

// turnWhos are the two project users the turns' properties run turns for.
var turnWhos = []DoorWho{{As: "devopsy-shop", Project: "00000000000000aa"}, {As: "devopsy-blog", Project: "00000000000000bb"}}

// logGenerations are the lines of every generation of the log at path, the rotated ones first:
// path's own, path.1, and the older ones a test's rotation kept as path.old.<n>.
func logGenerations(t *testing.T, path string) []Line {
	t.Helper()
	old, _ := filepath.Glob(path + ".old.*")
	var ls []Line
	for _, p := range append(old, path+".1", path) {
		ls = append(ls, logLinesAt(t, p)...)
	}
	return ls
}

// Whatever a project's turns meet, in whatever order (a door ended after any step of its turn, a
// log that takes no write, a state's second write refused, a rotation between two turns, or
// inside one after its state's write, its open or its write, a mark left by a wait that ran out,
// a flush of any size, hours going by), with each project having a turn between two rotations
// (two with none are 108's accepted double write): no cap key and no total holds more lines in
// an hour than its cap; every line a turn that went through wrote is in the log once; every count
// a turn made is written once, its hour's counts adding up to the turns counted in it; every
// count's line stands behind a line of its key, or its not-written line, in its hour; and once
// the faults are gone and the hour over, two flushes leave every state owing nothing.
func TestDoorTurnsHoldWhateverTheirOrder(t *testing.T) {
	t.Parallel()
	caps := DoorCaps{Total: 12, Cap: 4, Keys: 3}
	start := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	for seed := range uint64(45) {
		if msg := turnsThroughFaults(t, seed, caps, start); msg != "" {
			t.Fatalf("seed %d: %s", seed, msg)
		}
	}
}

// turnsThroughFaults runs one seed of TestDoorTurnsHoldWhateverTheirOrder, and says what did not
// hold, "" for nothing.
func turnsThroughFaults(t *testing.T, seed uint64, caps DoorCaps, start time.Time) string {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 7))
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	stateOf := func(who DoorWho) string { return filepath.Join(root, who.Project, "state") }
	clock := start
	end := ""
	var atStep func(step string)
	g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true, endAt: func(step string) bool {
		if atStep != nil {
			atStep(step)
		}
		return step == end
	}}
	// Every generation kept, for the checks: path.1 the last, as logrotate leaves it.
	generation := 0
	turned := map[string]bool{turnWhos[0].Project: true, turnWhos[1].Project: true}
	rotatedInTurn := false
	rotate := func() {
		if _, err := os.Stat(g.Path + ".1"); err == nil {
			_ = os.Rename(g.Path+".1", g.Path+".old."+fmt.Sprintf("%04d", generation))
		}
		_ = os.Rename(g.Path, g.Path+".1")
		_ = os.WriteFile(g.Path, nil, 0o600)
		generation++
		for p := range turned {
			turned[p] = false
		}
		rotatedInTurn = true
	}
	mayRotate := func() bool { return turned[turnWhos[0].Project] && turned[turnWhos[1].Project] }
	type through struct {
		l    Line
		fate Fate
		hour string
	}
	var went []through
	counted := map[string]int{}
	marked := 0
	// Dense hours reach the caps and the over keys, sparse ones cross more hours.
	pace := []int{20, 60, 300}[seed%3]
	for i := range 120 {
		clock = clock.Add(time.Duration(r.IntN(pace)) * time.Second)
		who := turnWhos[r.IntN(2)]
		hour := clock.UTC().Format(HourFormat)
		state := stateOf(who)
		if r.IntN(20) == 0 && mayRotate() {
			rotate()
		}
		if r.IntN(10) == 0 {
			_ = os.MkdirAll(filepath.Dir(state), 0o700)
			_ = os.WriteFile(filepath.Join(filepath.Dir(state), DoorGaveUp), nil, 0o600)
		}
		if hasMark(filepath.Dir(state)) {
			marked++
		}
		var l *Line
		if r.IntN(5) > 0 {
			l = &Line{As: who.As, Project: who.Project, Pid: i + 1, Env: who.Project + "/e" + strconv.Itoa(r.IntN(2))}
			switch r.IntN(6) {
			case 0:
				l.Kind, l.Phase, l.Verb = KindCompose, PhaseExec, "up"
			case 1:
				l.Kind, l.Phase, l.Verb, l.Service = KindCompose, PhaseExec, "exec", []string{"web", "db"}[r.IntN(2)]
			case 2:
				l.Kind, l.Phase, l.Asked = KindDoorRefused, PhaseNote, "up"
			case 3:
				l.Kind, l.Phase, l.What = KindDoorRequest, PhaseExec, []string{DoorRemoved, DoorVolumeMade}[r.IntN(2)]
			case 4:
				l.Kind, l.Phase, l.Image = KindImageFetch, PhaseNote, "registry.example.com/shop/web:"+strconv.Itoa(i)
			default:
				l.Kind, l.Phase, l.Key = KindSyncKeyAdded, PhaseEnd, "SHA256:k"+strconv.Itoa(i)
			}
		}
		end = [...]string{"", "", "", "", "", "", "state", "open", "cut", "written", "append"}[r.IntN(11)]
		// A log that takes no write, while it holds lines: an empty one the door cannot open
		// reads as a rotation's new log, waited for (rotationGap).
		unwritable := false
		if fi, err := os.Stat(g.Path); err == nil && fi.Size() > 0 {
			unwritable = r.IntN(8) == 0
		}
		secondRefused := r.IntN(10) == 0
		rotateAt := ""
		if r.IntN(15) == 0 && mayRotate() {
			rotateAt = []string{"state", "open", "written"}[r.IntN(3)]
		}
		rotatedInTurn = false
		atStep = func(step string) {
			if step == rotateAt {
				rotate()
			}
			if step == "written" && secondRefused {
				_ = os.Chmod(filepath.Dir(state), 0o500)
			}
		}
		if unwritable {
			_ = os.Chmod(g.Path, 0o400)
		}
		flush := []int{0, 1, 2, DoorFlushMax}[r.IntN(4)]
		gaveUp := DoorGaveUpLine(who)
		gaveUp.Env = who.Project + "/"
		fate, err := g.DoorTurn(state, who, caps, l, gaveUp, flush, func() {})
		atStep = nil
		_ = os.Chmod(g.Path, 0o600)
		_ = os.Chmod(filepath.Dir(state), 0o700)
		if !rotatedInTurn {
			turned[who.Project] = true
		}
		if l == nil {
			continue
		}
		if fate == FateCounted {
			counted[who.Project+" "+hour]++
		}
		if err == nil && end == "" {
			went = append(went, through{*l, fate, hour})
		}
	}
	// The faults gone and the hour over for every count: two flushes' turns of each project, the
	// first writing what is owed, the second finding nothing left.
	end, atStep = "", nil
	clock = clock.Add(2 * time.Hour)
	for range 2 {
		for _, who := range turnWhos {
			if _, err := g.DoorTurn(stateOf(who), who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
				return "a last flush's turn: " + err.Error()
			}
		}
	}
	for _, who := range turnWhos {
		if st := ReadDoorState(stateOf(who)); !st.Empty() || len(st.Owed) > 0 {
			return fmt.Sprintf("%s still owes after its last flushes: %d owed, %d counted", who.As, len(st.Owed), len(st.Counts))
		}
		if hasMark(filepath.Dir(stateOf(who))) {
			return who.As + "'s mark outlived its last flushes"
		}
	}
	ls := logGenerations(t, g.Path)
	type hourKey struct{ project, hour, key string }
	spent, totals := map[hourKey]int{}, map[hourKey]int{}
	firsts := map[hourKey]bool{}
	pids := map[int]int{}
	paid := map[string]int{}
	names := map[string]bool{}
	var counts []Line
	marksCounted := 0
	for _, l := range ls {
		if l.Count > 0 {
			name := l.Project + " " + owedName(l)
			if names[name] {
				return "a count written twice with a read reaching the first: " + name
			}
			names[name] = true
			counts = append(counts, l)
			// A mark's line counted is its turn's, not the turn's own line's.
			if l.Kind == KindLockGaveUp || l.Kind == KindNotWritten && l.Capped == KindLockGaveUp {
				marksCounted += l.Count
				continue
			}
			paid[l.Project+" "+l.Hour] += l.Count
			continue
		}
		when, _ := l.When()
		h := when.UTC().Format(HourFormat)
		if l.Kind == KindNotWritten {
			k, _ := countedKey(l)
			firsts[hourKey{l.Project, h, countKey(k)}] = true
			continue
		}
		pids[l.Pid]++
		// A sync's key has a total and no cap key.
		if sortOf(l) != SortKeys {
			spent[hourKey{l.Project, h, capKey(l)}]++
		}
		totals[hourKey{l.Project, h, sortOf(l)}]++
		if k, ok := doorKey(l); ok {
			firsts[hourKey{l.Project, h, countKey(k)}] = true
		}
	}
	for k, n := range spent {
		if n > caps.Cap {
			return fmt.Sprintf("%d lines of one cap key in an hour, past %d: %+v", n, caps.Cap, k)
		}
	}
	for k, n := range totals {
		if max := map[string]int{SortFacts: caps.Total, SortKeys: caps.Keys, SortClaims: caps.Total}[k.key]; n > max {
			return fmt.Sprintf("%d lines of %s in an hour, past %d: %+v", n, k.key, max, k)
		}
	}
	for name, n := range counted {
		if paid[name] != n {
			return fmt.Sprintf("%s: %d lines counted by its turns, %d in its counts' lines", name, n, paid[name])
		}
	}
	for name, n := range paid {
		if counted[name] != n {
			return fmt.Sprintf("%s: %d in its counts' lines, %d counted by its turns", name, n, counted[name])
		}
	}
	if marksCounted > marked {
		return fmt.Sprintf("%d marks' lines counted, of %d turns that found a mark", marksCounted, marked)
	}
	for _, l := range counts {
		key := l
		key.T, key.Count, key.Hour, key.Last, key.Msg = "", 0, "", "", ""
		if !firsts[hourKey{l.Project, l.Hour, countKey(key)}] {
			return fmt.Sprintf("a count's line with no line of its key in its hour: %+v", l)
		}
	}
	for _, d := range went {
		switch d.fate {
		case FateWritten:
			if pids[d.l.Pid] != 1 {
				return fmt.Sprintf("a line a turn that went through wrote is in the log %d times: %+v", pids[d.l.Pid], d.l)
			}
		case FateOver:
			found := false
			for k := range firsts {
				var key Line
				if k.project == d.l.Project && k.hour == d.hour && json.Unmarshal([]byte(k.key), &key) == nil && key.Kind == KindNotWritten && key.Capped == d.l.Kind {
					found = true
				}
			}
			if !found {
				return fmt.Sprintf("a line over its cap with no not-written line in its hour: %+v", d.l)
			}
		}
	}
	return ""
}

// A turn ends its project's sign, and the server's count of lines not taken, under its lock: the
// project's next turn, run as soon as the lock is let go, that fails (its state takes no write)
// keeps its sign and its count, whether the turn before it wrote a line or only counted one.
func TestDoorSignOutlivesATurnThatLetItsLockGo(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	for _, counted := range []bool{false, true} {
		g, state := doorTestLog(t)
		dir := filepath.Dir(state)
		// A key whose first line is in the log already, so the counted turn has nothing for the
		// log and ends the sign by its probe (logTakes); the other writes a line and syncs.
		exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		doorTurns(t, g, state, who, DoorCapsOf(0), exec)
		first := up
		if counted {
			first = exec
		}
		stop := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "stop", As: who.As, Project: who.Project}
		unlock := func() {
			// The project's next door, its turn right as the lock was let go: its state takes no
			// write (a disk that filled meanwhile).
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Error(err)
			}
			_, err := g.DoorTurn(state, who, DoorCapsOf(0), &stop, DoorGaveUpLine(who), DoorFlushMax, func() {})
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Error(err)
			}
			if err == nil {
				t.Error("the second turn's state took its write")
			}
		}
		fate, err := g.DoorTurn(state, who, DoorCapsOf(0), &first, DoorGaveUpLine(who), DoorFlushMax, unlock)
		if err != nil {
			t.Fatal(err)
		}
		if counted != (fate == FateCounted) {
			t.Fatalf("counted %v: the first turn's fate %v", counted, fateNames([]Fate{fate}))
		}
		if !slices.Contains(DoorSigns(filepath.Dir(dir)), filepath.Base(dir)) {
			t.Errorf("counted %v: the sign of a turn that failed after the last one let its lock go is gone", counted)
		}
		if n := UnwrittenCount(g.Unwritten); n != 1 {
			t.Errorf("counted %v: %d lines counted not taken, want the failed turn's one", counted, n)
		}
	}
}

// A turn takes the mark of a wait that ran out by renaming it, under the lock: a wait that runs
// out while the turn holds the lock past its mark's line makes a mark of its own, which the turn
// leaves for the next.
func TestAGiveUpDuringATurnKeepsItsMark(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	dir := filepath.Dir(state)
	markIn(t, dir)
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	g.test = &turnHooks{noSync: true, endAt: func(step string) bool {
		if step == "written" {
			// Another door's wait for the lock, held by this turn past its write, runs out: it
			// leaves the mark as doorLines.take does.
			f, err := os.OpenFile(filepath.Join(dir, DoorGaveUp), os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Error(err)
			} else {
				f.Close()
			}
		}
		return false
	}}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {}); err != nil {
		t.Fatal(err)
	}
	gaveUp := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindLockGaveUp {
			gaveUp++
		}
	}
	if gaveUp != 1 {
		t.Fatalf("%d lock-gave-up lines, want the first mark's", gaveUp)
	}
	if !hasMark(dir) {
		t.Error("a wait that ran out after the mark's line was written left no mark")
	}
}

// fillLog appends n bytes or more of the deploy user's lines to the log at path, as its releases
// would have written them, each near a line's most (MaxLine).
func fillLog(t *testing.T, path string, n int) {
	t.Helper()
	other := Line{T: Time(time.Now()), Kind: KindRelease, Phase: PhaseEnd, Env: "blog/prod", User: "deploy", Msg: strings.Repeat("x", MaxLine-200)}
	b, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for written := 0; written <= n; written += len(b) {
		if _, err := f.Write(b); err != nil {
			t.Fatal(err)
		}
	}
}

// The first turn after a rotation into a log others filled past twice the read's 4 MiB leaves its
// next read at the log's end as it found it, judged by where it began: the line it appends is
// read by the next turn and spends its place, and the cap holds.
func TestDoorTurnSpendsItsLinePastARotationIntoABusyLog(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := turnWhos[0]
	caps := DoorCaps{Total: 100, Cap: 2, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	// One hour for the three turns, whenever the test runs.
	at := time.Now().UTC().Truncate(time.Hour).Add(-90 * time.Minute)
	g.test = &turnHooks{clock: func() time.Time { return at }, noSync: true}
	doorTurns(t, g, state, who, caps, up)
	rotateLog(t, g.Path)
	fillLog(t, g.Path, 2*doorReadMax)
	// The cap's last line, the first turn since the rotation; the next is over the cap.
	if f := doorTurns(t, g, state, who, caps, up, up); f[0] != FateWritten || f[1] != FateOver {
		t.Errorf("a cap of 2 across a rotation into a log others filled: the second and third lines %v, want the cap's last written and the next over it", fateNames(f))
	}
	ups := 0
	for _, l := range append(logLinesAt(t, g.Path+".1"), logLinesAt(t, g.Path)...) {
		if who.owns(l) && l.Kind == KindCompose {
			ups++
		}
	}
	if ups > caps.Cap {
		t.Errorf("%d lines of one cap key in the hour, past its cap of %d", ups, caps.Cap)
	}
}

// The same read for a count: a door ended after its write of an owed count's line, on the first
// turn since a rotation into a log others filled, has the count paid by the next turn's read,
// written once.
func TestOwedCountWrittenOncePastOneRotationIntoABusyLog(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := turnWhos[0]
	state := owedCount(t, g, filepath.Join(filepath.Dir(g.Path), "turns"), who)
	rotateLog(t, g.Path)
	fillLog(t, g.Path, 2*doorReadMax)
	// The door ended after its write, before its state's second write.
	if err := flushTurn(t, endedAt(g, "written"), state, who); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
	}
	mine := 0
	for _, l := range countLines(t, g.Path+".1", g.Path) {
		if who.owns(l) {
			mine++
		}
	}
	if mine != 1 {
		t.Errorf("a count written %d times past one rotation, want once: its line is in the log the next turn reads", mine)
	}
}

// hostileWords is a string a caller chose for a field no site holds to a form (a release
// directory's name, a service's name in its own file, an image's reference): of any length up
// to max, of bytes JSON writes as they are, as two or as six each, invalid UTF-8 among them, and
// the bytes every line of the log starts with.
func hostileWords(r *rand.Rand, max int) string {
	alphabets := []string{"abcdefghijklmnopqrstuvwxyz0123456789-", "<>&", "\x00\x01\x1b\x7f", "\xff\xfe\xc0", "\"\\", "\u2028\u2029\u00e9\u4e16", `{"t":"`, " ,;:\n\t"}
	a := alphabets[r.IntN(len(alphabets))]
	n := min(max, []int{1, 14, 120, 255, max, r.IntN(max + 1)}[r.IntN(6)])
	b := make([]byte, 0, n)
	for len(b) < n {
		if a == `{"t":"` {
			b = append(b, a...)
			continue
		}
		b = append(b, a[r.IntN(len(a))])
	}
	return string(b[:n])
}

// Whatever a caller puts in the fields a line takes from it at any length (a release's
// directory's name, a service's name, an image's reference, the names a word acts on, a
// request's class, a refusal's words), through hours and flushes: every turn goes through;
// every row of the log is one line that parses, within the door's cap, with whose it is; a count
// is written once, never again at a later turn, its hour's counts adding up to the turns counted
// in it; and the states end owing nothing.
func TestHostileFieldsLeaveTurnsWhole(t *testing.T) {
	t.Parallel()
	caps := DoorCaps{Total: 30, Cap: 10, Keys: 3}
	start := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	for seed := range uint64(21) {
		if msg := hostileTurns(t, seed, caps, start); msg != "" {
			t.Fatalf("seed %d: %s", seed, msg)
		}
	}
}

// hostileTurns runs one seed of TestHostileFieldsLeaveTurnsWhole, and says what did not hold, ""
// for nothing.
func hostileTurns(t *testing.T, seed uint64, caps DoorCaps, start time.Time) string {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 11))
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	clock := start
	g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true}
	who := turnWhos[0]
	state := filepath.Join(root, who.Project, "state")
	// A few values a caller repeats, so that keys meet again within an hour: of any bytes, or
	// of lengths that land a line within a count's fields of the door's cap, where a key's
	// count's line stops holding its key (doorKey). An environment's names are held to their
	// form where they are claimed (uids.NameRe), so only their length is a caller's.
	releases := []string{"20261019214911", hostileWords(r, 255)}
	services := []string{"web", hostileWords(r, 2000)}
	envs := []string{"prod", strings.Repeat("e", 150+r.IntN(47))}
	if seed%2 == 0 {
		releases[1], services[1] = strings.Repeat("r", r.IntN(256)), strings.Repeat("s", 300+r.IntN(400))
	}
	counted := map[string]int{}
	for i := range 150 {
		clock = clock.Add(time.Duration(r.IntN(60)) * time.Second)
		l := Line{As: who.As, Project: who.Project, Pid: i + 1, Env: DoorEnv("shop/" + envs[r.IntN(len(envs))]), User: "deploy"}
		// A client hands an op or none, and a server reads a boot id or none: a line with
		// neither is shorter than its count's line, which has neither either.
		if r.IntN(2) == 0 {
			l.Op, l.Boot = "1764597611.3fa2c1", "0b0b0b0b-0b0b-0b0b-0b0b-0b0b0b0b0b0b"
		}
		switch r.IntN(6) {
		case 4:
			l.Kind, l.Phase, l.What = KindDoorRequest, PhaseExec, DoorFormClass("snapshot tar")
		case 5:
			exit := 5
			l.Kind, l.Phase, l.Asked, l.Exit, l.Code, l.What = KindDoorRefused, PhaseNote, "compose", &exit, "W0013", DoorRefusedVet
		case 0:
			l.Kind, l.Phase, l.Verb, l.Flags = KindCompose, PhaseExec, "up", []string{"-d", "--wait"}
			l.SetChanged([]string{services[r.IntN(len(services))], services[r.IntN(len(services))]})
			l.Release = releases[r.IntN(len(releases))]
		case 1, 2:
			l.Kind, l.Phase, l.Verb, l.Service, l.Release = KindCompose, PhaseExec, []string{"exec", "run"}[r.IntN(2)], services[r.IntN(len(services))], releases[r.IntN(len(releases))]
			l.TTY = r.IntN(2) == 0
		default:
			l.Kind, l.Phase, l.Image, l.Digest = KindImageFetch, PhaseNote, hostileWords(r, 3000), "sha256:"+hostileWords(r, 64)
		}
		fate, err := g.DoorTurn(state, who, caps, &l, DoorGaveUpLine(who), []int{1, DoorFlushMax}[r.IntN(2)], func() {})
		if err != nil {
			return fmt.Sprintf("a turn of %+v: %v", l, err)
		}
		if fate == FateCounted {
			counted[clock.UTC().Format(HourFormat)]++
		}
	}
	clock = clock.Add(2 * time.Hour)
	for range 2 {
		if _, err := g.DoorTurn(state, who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			return fmt.Sprintf("a last flush's turn: %v", err)
		}
	}
	size := func() int64 {
		fi, err := os.Stat(g.Path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	settled := size()
	// Later turns of another hour append their own lines and no count again.
	clock = clock.Add(time.Hour)
	for range 3 {
		if _, err := g.DoorTurn(state, who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			return fmt.Sprintf("a later flush's turn: %v", err)
		}
	}
	if now := size(); now != settled {
		return fmt.Sprintf("the log grew by %d bytes at turns with nothing to write", now-settled)
	}
	if st := ReadDoorState(state); !st.Empty() || len(st.Owed) > 0 {
		return fmt.Sprintf("the state still owes %d and counts %d", len(st.Owed), len(st.Counts))
	}
	b, err := os.ReadFile(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	paid := map[string]int{}
	names := map[string]bool{}
	for _, raw := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		var l Line
		if len(raw)+1 > MaxDoorLine || json.Unmarshal([]byte(raw), &l) != nil || !who.owns(l) || len(parseLogLine(raw)) != 1 {
			return fmt.Sprintf("a row of %d bytes that is no line of the project's within the cap: %q", len(raw)+1, raw)
		}
		if l.Count == 0 {
			continue
		}
		if name := owedName(l); names[name] {
			return fmt.Sprintf("a count written twice: %s", name)
		} else {
			names[name] = true
		}
		paid[l.Hour] += l.Count
	}
	for hour, n := range counted {
		if paid[hour] != n {
			return fmt.Sprintf("%s: %d lines counted by the turns, %d in the counts' lines", hour, n, paid[hour])
		}
	}
	return ""
}

// A turn's line past a cap, its not-written, is the request's own and names its writer as its
// line does; a count's line and a mark's lock-gave-up stand for many requests, none of them the
// writer's, so they name no process or invocation, as the deploy user's own counts' lines name
// none: a reader joining lines by op or pid would find the writer doing what others did.
func TestDoorTurnsNameAWriterOnlyOnARequestsOwnLines(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	writer := Line{User: "deploy", Pid: 4242, Boot: "0f0e0d0c-0b0a-4908-8706-050403020100", Op: "1764597611.3fa2c1"}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project,
		User: writer.User, Pid: writer.Pid, Boot: writer.Boot, Op: writer.Op}
	state := owedCount(t, g, root, who)
	// The door's turns: the owed count's line, then past a cap of one a not-written line, and one
	// more counted under it.
	caps := DoorCaps{Total: 100, Cap: 1, Keys: 10}
	doorTurns(t, g, state, who, caps, up, up, up)
	// The flush's: a mark's line and the count past the cap, once its hour is over.
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T01:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	markIn(t, filepath.Dir(state))
	g.FlushDoorTurns(root, liveOwners(who), func(l *Line) { l.User = "deploy" }, "", time.Time{})
	seen := map[string]bool{}
	for _, l := range logLinesAt(t, g.Path)[1:] {
		named := l.Pid != 0 || l.Boot != "" || l.Op != ""
		switch {
		case l.Kind == KindLockGaveUp:
			seen["mark"] = !named
		case l.Count > 0 && l.Hour == "2000-01-01T00:00:00Z":
			seen["door's count"] = !named
		case l.Count > 0:
			seen["flush's count"] = !named
		case l.Kind == KindNotWritten:
			seen["not-written"] = l.User == writer.User && l.Pid == writer.Pid && l.Boot == writer.Boot && l.Op == writer.Op
		}
	}
	for _, k := range []string{"mark", "door's count", "flush's count", "not-written"} {
		if !seen[k] {
			t.Errorf("the %s line missing, or naming a writer where it should not or not where it should: %v", k, seen)
		}
	}
}

// A project's counts not yet written, for its read, are its own directory's alone and of the
// hours its age reaches; its mark's by the mark's time.
func TestDoorPendingOfTheReadsHours(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	who := DoorWho{As: "devopsy-shop", Project: "0123456789abcdef"}
	for _, name := range []string{who.Project, "fedcba9876543210"} {
		st := &DoorState{Counts: map[string]*countEntry{
			"new": {Line: Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: name}, Hour: hour.Format(HourFormat), Count: 2, Last: Time(now)},
		}, Owed: map[string]*countEntry{
			"old": {Line: Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "run", As: who.As, Project: name}, Hour: hour.Add(-5 * time.Hour).Format(HourFormat), Count: 4, Last: Time(hour.Add(-5 * time.Hour))},
		}}
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := st.write(filepath.Join(dir, name, "state")); err != nil {
			t.Fatal(err)
		}
	}
	owners := func(name string) (DoorOwner, bool) { return DoorOwner{Who: who, Level: "shop/"}, name == who.Project }
	verbs := func(ps []Pending) string {
		var v []string
		for _, p := range ps {
			v = append(v, p.Line.Verb)
		}
		slices.Sort(v)
		return strings.Join(v, " ")
	}
	if got := verbs(DoorPendingOf(dir, who.Project, owners, nil, now.Add(-time.Hour))); got != "exec" {
		t.Errorf("the last hour's: %q, want exec", got)
	}
	if got := verbs(DoorPendingOf(dir, who.Project, owners, nil, now.Add(-24*time.Hour))); got != "exec run" {
		t.Errorf("the last day's: %q, want exec run", got)
	}
}

// A read lock held is a read of its project's under way, and CollectReadLocks leaves it even
// where the owners it was given do not name its user (a flush whose owners were read before a
// new user's add, that user's first read taking the lock meanwhile): it removes a lock only while
// holding it, tried once, so a second read of the project never runs beside the first.
func TestCollectReadLocksLeavesAReadUnderWay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "0123456789abcdef"+DoorReadSuffix)
	held := errors.New("held")
	first, err := pathlock.TakeOnce(file, syscall.LOCK_EX, held)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	// Owners read before the user was added: none of them names it.
	stale := func(string) (DoorOwner, bool) { return DoorOwner{}, false }
	CollectReadLocks(dir, stale, "")
	second, err := pathlock.TakeOnce(file, syscall.LOCK_EX, held)
	if err == nil {
		second.Close()
		t.Errorf("a second read took the project's read lock while the first held it: the collect removed a held lock")
	} else if !errors.Is(err, held) {
		t.Errorf("the second take: %v", err)
	}
}

// readAsTheDoor reads what a project user's read shows of the project whose id is id, as
// the door's activityRead does: look, its one look at the project's state, taken before; the
// scan of the log at path, each line of the project's paying a row of look (Pays), and the rows
// left (Unpaid). It is the rows shown and the lines shown.
func readAsTheDoor(t *testing.T, path, id string, look []Pending) ([]Pending, []Line) {
	t.Helper()
	var paid []Entry
	var lines []Line
	_, err := Scan(path, time.Now().Add(-24*time.Hour), 1<<20, time.Now().Add(time.Minute), func(e Entry) (string, bool) {
		if !e.Parsed || e.Open != "" || e.Pending != "" || e.Line.Project != id {
			return "", false
		}
		if Pays(look, e.Line) {
			paid = append(paid, e)
		}
		lines = append(lines, e.Line)
		return e.Raw, true
	})
	if err != nil {
		t.Fatal(err)
	}
	return Unpaid(look, paid), lines
}

// gaveUpShown counts the waits given up on the project's turn a read shows, its rows of a mark
// and its lock-gave-up lines, and gives their times.
func gaveUpShown(rows []Pending, lines []Line) (int, []string) {
	var at []string
	for _, p := range rows {
		if p.Line.Kind == KindLockGaveUp {
			at = append(at, "row "+p.Line.T)
		}
	}
	for _, l := range lines {
		if l.Kind == KindLockGaveUp {
			at = append(at, "line "+l.T)
		}
	}
	return len(at), at
}

// A mark made after a turn read its clock and before it took the mark (a wait for the project's
// turn that ran out while the turn read the log) is shown once by a read that looked at it before
// the turn wrote its line: the line carries the mark's own time (its last), whatever the turn's
// clock, and pays the mark's row by it (pays).
func TestAMarkTakenAfterItsTurnsClockIsShownOnce(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	// The project's state and directory, by a first fact.
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, gaveUp, DoorFlushMax, func() {}); err != nil {
		t.Fatal(err)
	}
	var look []Pending
	g.test = &turnHooks{noSync: true, clock: func() time.Time {
		// The turn's clock, read as the turn begins; its read of the log takes it a second.
		at := time.Now().Add(-time.Second)
		// Meanwhile another door's wait for the project's turn runs out, leaving the mark as
		// doorLines.take does, and a read looks at the project's state.
		markIn(t, dir)
		look = DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
		return at
	}}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if hasMark(dir) {
		t.Fatal("the turn left the mark: it did not take it")
	}
	if n, _ := gaveUpShown(look, nil); n != 1 {
		t.Fatalf("the read's look: %+v, want the mark's row", look)
	}
	rows, lines := readAsTheDoor(t, g.Path, who.Project, look)
	if n, at := gaveUpShown(rows, lines); n != 1 {
		t.Errorf("one wait given up, shown %d times: %v", n, at)
	}
}

// Each mark file is a row of its own (DoorPendingOf): a turn that took a mark and wrote its line,
// then ended before removing it, leaves the taken mark beside one made since by another wait,
// and the taken mark's line pays its own row alone, the later wait still shown.
func TestATakenMarksLineLeavesALaterMarkShown(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	// The first wait that ran out, two minutes ago.
	markIn(t, dir)
	first := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), first, first); err != nil {
		t.Fatal(err)
	}
	// A turn a minute ago takes it and writes its line, then ends before removing it.
	at := time.Now().Add(-time.Minute)
	g.test = &turnHooks{noSync: true, clock: func() time.Time { return at }, endAt: func(step string) bool { return step == "written" }}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, DoorGaveUpTaken)); err != nil {
		t.Fatalf("the turn ended past its write left no taken mark: %v", err)
	}
	// A second wait runs out now: its mark, its line not written.
	markIn(t, dir)
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
	rows, lines := readAsTheDoor(t, g.Path, who.Project, look)
	shown, times := gaveUpShown(rows, lines)
	// The next turn writes the second wait's line: the log's own count of the waits.
	g.test = &turnHooks{noSync: true}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	written := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindLockGaveUp {
			written++
		}
	}
	if written != 2 {
		t.Fatalf("the log holds %d lock-gave-up lines once the next turn ran, want the two waits'", written)
	}
	if shown != written {
		t.Errorf("two waits given up, the read showed %d: %v", shown, times)
	}
}

// A mark's line past its kind's cap on its level is written as a not-written line in its place
// (FateOver), which carries the mark's time as its line would and pays the mark's row: a read
// that looked at the mark before that turn shows the wait once.
func TestAMarksLinePastItsCapPaysItsRow(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	caps := DoorCaps{Total: 100, Cap: 1, Keys: 10}
	// One hour for the two turns and the second mark between them, whenever the test runs.
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	turnAt := func(at time.Time) {
		t.Helper()
		g.test = &turnHooks{noSync: true, clock: func() time.Time { return at }}
		if _, err := g.DoorTurn(state, who, caps, nil, gaveUp, 0, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	// A first wait that ran out, its line written: the cap of its kind on its level reached.
	markIn(t, dir)
	turnAt(hour.Add(10 * time.Minute))
	// A second wait runs out, and a read looks at the project's state.
	markIn(t, dir)
	second := hour.Add(15 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), second, second); err != nil {
		t.Fatal(err)
	}
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-24*time.Hour))
	// The next turn takes it: its line past the cap, a not-written line written in its place.
	turnAt(hour.Add(20 * time.Minute))
	rows, lines := readAsTheDoor(t, g.Path, who.Project, look)
	n, times := gaveUpShown(rows, lines)
	over := 0
	for _, l := range lines {
		if l.Kind == KindNotWritten && l.Capped == KindLockGaveUp {
			over++
		}
	}
	if over != 1 {
		t.Fatalf("the second mark's line: %d not-written lines in its place, want 1: %+v", over, lines)
	}
	if n+over != 2 {
		t.Errorf("two waits given up, the read showed %d (%v, and %d not-written line)", n+over, times, over)
	}
}

// A line a turn wrote before a wait gave up pays no row of that wait's mark: the mark is made
// while the turn holds the lock, after the turn took what there was to take, so its own
// lock-gave-up comes with a later turn, and until then a read's look shows it as a row. A mark's
// row is paid by identity, its own time in the line's last, never by times compared, so neither
// the line of a mark the turn took nor a claimed wait on another lock pays it, a second apart or
// in the one millisecond.
func TestALineWrittenBeforeAMarkNeverPaysIt(t *testing.T) {
	t.Parallel()
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	owners := func(string) (DoorOwner, bool) {
		return DoorOwner{Who: who, Caps: DoorCapsOf(0), Level: "shop/"}, true
	}
	for _, c := range []struct {
		name string
		// later is how long after the turn's clock the wait gave up.
		later time.Duration
		// claim: the turn's line is a claimed wait on the images lock, with no mark to take.
		claim bool
	}{
		{"the line of a mark the turn took, the wait a second after its clock", time.Second, false},
		{"the line of a mark the turn took, the wait in its clock's millisecond", 400 * time.Microsecond, false},
		{"a claimed wait on the images lock, the wait in its clock's millisecond", 400 * time.Microsecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, state := doorTestLog(t)
			dir := filepath.Dir(state)
			// The turn's clock, a fifth into its millisecond.
			clock := time.Now().Truncate(time.Millisecond).Add(200 * time.Microsecond)
			var own *Line
			if c.claim {
				l, err := Claimed(Line{Kind: KindLockGaveUp, Phase: PhaseNote, Lock: LockImages, Env: "shop/prod"}, "shop")
				if err != nil {
					t.Fatal(err)
				}
				l = DoorClaim(l, who, "deploy", "")
				own = &l
			} else {
				// An earlier wait's mark, which the turn takes and writes.
				markIn(t, dir)
				if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), clock.Add(-5*time.Second), clock.Add(-5*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true, endAt: func(step string) bool {
				if step != "state" {
					return false
				}
				// Past its take, the turn still holding the lock: another request's wait for it
				// runs out and leaves its mark, as doorLines.take does.
				mark := filepath.Join(dir, DoorGaveUp)
				f, err := os.OpenFile(mark, os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Error(err)
					return false
				}
				f.Close()
				if err := os.Chtimes(mark, clock.Add(c.later), clock.Add(c.later)); err != nil {
					t.Error(err)
				}
				return false
			}}
			gaveUp := DoorGaveUpLine(who)
			gaveUp.Env = "shop/"
			if _, err := g.DoorTurn(state, who, DoorCapsOf(0), own, gaveUp, DoorFlushMax, func() {}); err != nil {
				t.Fatal(err)
			}
			// What the turn wrote: the one lock-gave-up, its own or its mark's.
			read, err := ReadSince(g.Path, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if len(read.Entries) != 1 || read.Entries[0].Line.Kind != KindLockGaveUp || read.Entries[0].Line.Claim != c.claim {
				t.Fatalf("the turn wrote %+v, want its one lock-gave-up", read.Entries)
			}
			if _, err := os.Lstat(filepath.Join(dir, DoorGaveUp)); err != nil {
				t.Fatalf("the later wait's mark is not there for the next turn: %v", err)
			}
			// A read's one look, after the turn: the later wait's mark, its line not written yet.
			look := DoorPendingOf(filepath.Dir(dir), filepath.Base(dir), owners, nil, time.Time{})
			if len(look) != 1 || look[0].Line.Kind != KindLockGaveUp || look[0].Line.Lock != LockActivity {
				t.Fatalf("the look gave %+v, want the mark's one row", look)
			}
			if left := Unpaid(look, read.Entries); len(left) != 1 {
				t.Errorf("the line written before the wait gave up (t %s, lock %s, claim %v) paid the row of its mark (t %s): the wait is shown as no row and no line",
					read.Entries[0].Line.T, read.Entries[0].Line.Lock, read.Entries[0].Line.Claim, look[0].Line.T)
			}
		})
	}
}

// A turn that took a mark and ended before removing it (its door ended anywhere in the turn, an
// ask's end included) leaves the taken mark, and a wait that runs out meanwhile leaves a mark
// beside it, each a row of a read's look (DoorPendingOf). The next turn removes the taken mark
// whose line the log holds, else writes its line, and takes a new mark only where none is left
// (DoorTurn): once the turns that follow took every mark, each wait has one line, its own time
// in its last, and every row of the look is paid.
func TestATakenMarksWaitsKeepTheirRow(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"state", "open", "cut", "written", "append"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			takenMarkKeepsItsRow(t, step)
		})
	}
}

// takenMarkKeepsItsRow is TestATakenMarksWaitsKeepTheirRow with the first turn ended at step.
func takenMarkKeepsItsRow(t *testing.T, step string) {
	g, _ := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	dir := filepath.Join(root, who.Project)
	state := filepath.Join(dir, "state")
	owners := liveOwners(who)
	gaveUp := DoorGaveUpLine(who)
	gaveUp.Env = who.Project + "/"
	// The first wait that ran out, two minutes ago.
	first := time.Now().Add(-2 * time.Minute)
	markIn(t, dir)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), first, first); err != nil {
		t.Fatal(err)
	}
	// A turn takes it and ends at step: its line not written yet, cut, or written and its mark
	// not removed.
	g.test = &turnHooks{noSync: true, endAt: func(at string) bool { return at == step }}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, DoorGaveUpTaken)); err != nil && step != "append" {
		t.Fatalf("the turn ended at %s left no taken mark: %v", step, err)
	}
	// A second wait runs out a minute ago: its mark beside the taken one. A read looks.
	second := time.Now().Add(-time.Minute)
	markIn(t, dir)
	if err := os.Chtimes(filepath.Join(dir, DoorGaveUp), second, second); err != nil {
		t.Fatal(err)
	}
	look := DoorPendingOf(root, who.Project, owners, nil, time.Now().Add(-time.Hour))
	if n, at := gaveUpShown(look, nil); n < 1 {
		t.Fatalf("the read's look: %d rows (%v), want the marks'", n, at)
	}
	// The turns that follow, as the read's scan goes on, until no mark is left.
	g.test = &turnHooks{noSync: true}
	for i := 0; i < 3 && hasMark(dir); i++ {
		if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, gaveUp, 0, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	if hasMark(dir) {
		t.Fatal("three turns left a mark")
	}
	rows, lines := readAsTheDoor(t, g.Path, who.Project, look)
	if len(rows) != 0 {
		_, at := gaveUpShown(rows, lines)
		t.Errorf("rows of the look no line pays once the turns took every mark: %+v (shown: %v)", rows, at)
	}
	// Each mark's line once, by its own time.
	at := map[string]int{}
	for _, l := range lines {
		if l.Kind == KindLockGaveUp {
			at[l.Last]++
		}
	}
	if at[Time(first)] != 1 || at[Time(second)] != 1 || len(at) != 2 {
		t.Errorf("the lock-gave-up lines by their last: %v, want one for each wait, %s and %s", at, Time(first), Time(second))
	}
}
