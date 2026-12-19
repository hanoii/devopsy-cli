package activity

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

// logLinesAt are the lines of the log at path.
func logLinesAt(t *testing.T, path string) []Line {
	t.Helper()
	b, _ := os.ReadFile(path)
	var ls []Line
	for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if e := Parse(raw); raw != "" && e.Parsed {
			ls = append(ls, e.Line)
		}
	}
	return ls
}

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
	if len(nw) != 2 || nw[0].Env != "shop/prod" || nw[0].Capped != KindCompose || nw[0].Verb != "up" || nw[1].Env != "" || nw[1].Verb != "up" {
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
// leaves owed until a read finds them in the log: a turn ended between its state and its append
// leaves them owed, never lost. A flush's turn has no line of its own, and a state with nothing
// owed is quiet.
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
	if st := ReadDoorState(state); len(st.Owed) != 1 {
		t.Errorf("owed before a read found its line: %+v", st.Owed)
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if st := ReadDoorState(state); len(st.Owed) != 0 || !st.Quiet(time.Now()) {
		t.Errorf("owed once its line was read: %+v", st.Owed)
	}
	if n := len(logLinesAt(t, g.Path)); n != 2 {
		t.Errorf("the count's line written again: %d lines", n)
	}
}

// A flush writes what each project's state owes, the lock tried once and a held one skipped,
// and removes the directory of a user no longer live once it owes nothing, a live one kept;
// the pending counts read from the states with nothing written, one whose line the log holds
// left out.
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
	if n := len(DoorPendingLines(root, nil)); n != 3 {
		t.Errorf("pending before the flush: %d, want 3", n)
	}
	held, err := os.OpenFile(filepath.Join(root, "held", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if ok, err := tryLock(held); !ok || err != nil {
		t.Fatal("the held lock", err)
	}
	live := func(name string) bool { return name == "live" || name == "quiet" || name == "held" }
	g.FlushDoorTurns(root, live, "", time.Time{})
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
	// live's count written, not yet read back: left out of the pending as its line is read.
	ps := DoorPendingLines(root, readAll(t, g.Path))
	if len(ps) != 1 || ps[0].Line.Project != "held" || ps[0].State != PendingDue {
		t.Errorf("pending after the flush: %+v", ps)
	}
}

// readAll is the log's entries at path.
func readAll(t *testing.T, path string) []Entry {
	t.Helper()
	var es []Entry
	for _, l := range logLinesAt(t, path) {
		es = append(es, Entry{Parsed: true, Line: l})
	}
	return es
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
