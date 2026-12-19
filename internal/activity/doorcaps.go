package activity

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// The caps of the lines the door writes for a project user (internals/activity.md): per key and
// clock hour, the log itself the count of what was written. A line spends its place by being in
// the log; what is only counted is in a small state of the project's (DoorState), which a turn
// (Log.DoorTurn) reads, decides and writes under the project's own lock, its caller's.

// DoorLines is a project user's lines an hour by default, its facts' and its claims' totals
// each (DoorCapsOf): its entry's activity-lines raises it.
const DoorLines = 200

// The bounds of a state: the over keys a sort makes before its facts count by kind alone, the
// owed counts it keeps, the owed lines a door's turn appends, and the log a turn reads.
const (
	doorOverKeys = 64
	doorOwedMax  = 1000
	DoorFlushMax = 50
	doorReadMax  = 4 << 20
)

// DoorCaps are one project user's caps: its facts' and its claims' total an hour, the lines of
// one cap key (a kind on an environment), and its sync keys' total.
type DoorCaps struct{ Total, Cap, Keys int }

// DoorCapsOf are the caps of a user whose entry says lines (DoorLines by default): the cap and
// the keys' total 3 in 20 of it, one at the least.
func DoorCapsOf(lines int) DoorCaps {
	if lines < 1 {
		lines = DoorLines
	}
	return DoorCaps{Total: lines, Cap: max(1, lines*3/20), Keys: max(1, lines*3/20)}
}

// The sorts of a project's lines, each a section of its state with its own total, cap keys, count
// keys and over keys: no claim stands before a fact, and nothing but a key's add before a key.
const (
	SortFacts  = "facts"
	SortClaims = "claims"
	SortKeys   = "keys"
)

// sortOf is l's sort: a claim by its claim, a key's add by its kind, a not-written line by the
// kind it stands for, every other line a fact.
func sortOf(l Line) string {
	switch {
	case l.Claim:
		return SortClaims
	case l.Kind == KindSyncKeyAdded, l.Kind == KindNotWritten && l.Capped == KindSyncKeyAdded:
		return SortKeys
	}
	return SortFacts
}

// DoorWho is whose lines a state counts: a project user (As) and its id (Project, "" for a
// user with none), or the server's own lines from the door (Server): every admin-code with no as.
type DoorWho struct {
	As, Project string
	Server      bool
}

// owns says whether l is one of who's lines.
func (w DoorWho) owns(l Line) bool {
	if w.Server {
		return l.As == "" && l.Kind == KindAdminCode
	}
	return l.As == w.As && l.Project == w.Project
}

// DoorState is a project's state, one JSON text replaced whole: where in the log its last read
// ended, its hour, each sort's section, the counts that are only counts this hour, and the
// counts owed (a past hour's whose line the log does not hold yet), each by its key's name and
// hour.
type DoorState struct {
	// Who is whose lines it counts, for a flush, which knows only its directory.
	Who    DoorWho                `json:"who"`
	Read   Position               `json:"read"`
	Hour   string                 `json:"hour"`
	Sorts  map[string]*doorSort   `json:"sorts,omitempty"`
	Counts map[string]*countEntry `json:"counts,omitempty"`
	Owed   map[string]*countEntry `json:"owed,omitempty"`
}

// doorSort is a sort's section of the hour: its total, each cap key's lines, the count keys
// and the over keys made (by a line of theirs in the log).
type doorSort struct {
	Total int             `json:"total,omitempty"`
	Caps  map[string]int  `json:"caps,omitempty"`
	Made  map[string]bool `json:"made,omitempty"`
	Over  map[string]bool `json:"over,omitempty"`
}

// sort is the section of name, made when missing.
func (st *DoorState) sort(name string) *doorSort {
	if st.Sorts == nil {
		st.Sorts = map[string]*doorSort{}
	}
	s := st.Sorts[name]
	if s == nil {
		s = &doorSort{Caps: map[string]int{}, Made: map[string]bool{}, Over: map[string]bool{}}
		st.Sorts[name] = s
	}
	if s.Caps == nil {
		s.Caps = map[string]int{}
	}
	if s.Made == nil {
		s.Made = map[string]bool{}
	}
	if s.Over == nil {
		s.Over = map[string]bool{}
	}
	return s
}

// capKey is l's cap key: its kind, its environment and whether it is a counted one.
func capKey(l Line) string {
	_, counted := countedKey(l)
	b, _ := json.Marshal(struct {
		Kind, Env string
		Counted   bool
	}{l.Kind, l.Env, counted})
	return string(b)
}

// overKey is the not-written line l counts under past a cap (env its environment) or a total
// (env ""), as its count key (KindNotWritten's): its kind, and for a fact its verb or class,
// whose; never a claimed field.
func overKey(l Line, env string) Line {
	k := Line{Kind: KindNotWritten, Phase: PhaseNote, Env: env, Capped: l.Kind, As: l.As, Project: l.Project, Claim: l.Claim}
	if !l.Claim {
		k.Verb, k.What = l.Verb, l.What
	}
	key, _ := countedKey(k)
	return key
}

// The fates of a line (Fate).
type Fate int

const (
	// FateWritten: the line is written.
	FateWritten Fate = iota
	// FateCounted: the line is counted under a key made already (its count key, or an over
	// key), and nothing more.
	FateCounted
	// FateOver: the line is over a cap or a total and its over key's first: its not-written
	// line is written in its place.
	FateOver
)

// Fate is l's fate in st under caps, l as Encode wrote it, and the key it is counted under or
// the not-written line written in its place, by the rule alone: a counted kind whose count key
// is made is counted; one whose cap key has caps.Cap lines is over its cap; one whose sort's total
// is reached is over its total; else written. Over a cap or a total, a line counts under its
// over key once that is made, its not-written line written while its sort has fewer than 64
// over keys; past them a fact counts by its kind and its verb or class alone, with no
// environment, behind one not-written line of its own. A sync's key has a total and no cap
// key; the server's lines (who.Server) one count key a code, and no cap or total.
func (st *DoorState) Fate(l Line, caps DoorCaps, who DoorWho) (Fate, Line) {
	s := st.sort(sortOf(l))
	key, counted := countedKey(l)
	if counted && s.Made[countKey(key)] {
		return FateCounted, key
	}
	if who.Server {
		return FateWritten, l
	}
	over := Line{}
	switch {
	case sortOf(l) == SortKeys:
		if s.Total < caps.Keys {
			return FateWritten, l
		}
		over = overKey(l, "")
	case s.Caps[capKey(l)] >= caps.Cap:
		over = overKey(l, l.Env)
	case s.Total >= caps.Total:
		over = overKey(l, "")
	default:
		return FateWritten, l
	}
	name := countKey(over)
	switch {
	case s.Over[name]:
		return FateCounted, over
	case len(s.Over) < doorOverKeys || over.Env == "":
		return FateOver, over
	}
	// Past its sort's over keys: by its kind and its verb or class alone.
	over = overKey(l, "")
	if s.Over[countKey(over)] {
		return FateCounted, over
	}
	return FateOver, over
}

// read takes l, one of who's lines read in the log, into st: a count's line pays what st owes
// for it; one landed in st's hour spends its sort's total and its cap key's and makes its count
// key, a not-written one making its over key and spending neither.
func (st *DoorState) read(l Line) {
	if l.Count > 0 || l.Hour != "" {
		name := owedName(l)
		if e := st.Owed[name]; e != nil && e.Count == l.Count && e.Last == l.Last {
			delete(st.Owed, name)
		}
		return
	}
	when, ok := l.When()
	if !ok || when.UTC().Format(HourFormat) != st.Hour {
		return
	}
	s := st.sort(sortOf(l))
	if l.Kind == KindNotWritten {
		key, _ := countedKey(l)
		s.Over[countKey(key)] = true
		return
	}
	s.Total++
	s.Caps[capKey(l)]++
	if key, counted := countedKey(l); counted {
		s.Made[countKey(key)] = true
	}
}

// owedName is the name a count's line l is owed under: its key's and its hour.
func owedName(l Line) string {
	key := l
	key.T, key.Count, key.Hour, key.Last, key.Msg = "", 0, "", "", ""
	return countKey(key) + " " + l.Hour
}

// newHour moves st to hour: its counts that are only counts become owed under the hour they
// were counted in, those past doorOwedMax counted unwritten (their number), and its sorts start
// anew.
func (st *DoorState) newHour(hour string) (lost int) {
	if st.Hour == hour {
		return 0
	}
	if st.Owed == nil {
		st.Owed = map[string]*countEntry{}
	}
	for name, e := range st.Counts {
		if e == nil || e.Count == 0 {
			continue
		}
		if len(st.Owed) >= doorOwedMax {
			lost++
			continue
		}
		st.Owed[name+" "+e.Hour] = e
	}
	st.Hour, st.Sorts, st.Counts = hour, nil, nil
	return lost
}

// count counts one more line under key at t.
func (st *DoorState) count(key Line, t string) {
	if st.Counts == nil {
		st.Counts = map[string]*countEntry{}
	}
	name := countKey(key)
	e := st.Counts[name]
	if e == nil {
		e = &countEntry{Line: key, Hour: st.Hour}
		st.Counts[name] = e
	}
	e.Count++
	e.Last = t
}

// owedLines are the lines st owes, the oldest first, n at most (all where n is 0).
func (st *DoorState) owedLines(n int) []Line {
	es := make([]*countEntry, 0, len(st.Owed))
	for _, e := range st.Owed {
		es = append(es, e)
	}
	slices.SortFunc(es, func(a, b *countEntry) int {
		return cmp.Or(cmp.Compare(a.Hour, b.Hour), cmp.Compare(a.Last, b.Last), cmp.Compare(countKey(a.Line), countKey(b.Line)))
	})
	if n > 0 && len(es) > n {
		es = es[:n]
	}
	ls := make([]Line, 0, len(es))
	for _, e := range es {
		ls = append(ls, e.countLine())
	}
	return ls
}

// Quiet says whether st has nothing for the log at now: nothing owed, and nothing only counted
// in an hour now over (a flush leaves it with no lock).
func (st *DoorState) Quiet(now time.Time) bool {
	if len(st.Owed) > 0 {
		return false
	}
	if st.Hour == now.UTC().Format(HourFormat) {
		return true
	}
	for _, e := range st.Counts {
		if e != nil && e.Count > 0 {
			return false
		}
	}
	return true
}

// Empty says whether st owes and counts nothing: a directory no user counts under goes then.
func (st *DoorState) Empty() bool {
	if len(st.Owed) > 0 {
		return false
	}
	for _, e := range st.Counts {
		if e != nil && e.Count > 0 {
			return false
		}
	}
	return true
}

// ReadDoorState is the state in file, a new one where it is not there or does not parse.
func ReadDoorState(file string) *DoorState {
	st := &DoorState{}
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, st) != nil {
		return &DoorState{}
	}
	return st
}

// write replaces file with st whole: a temporary file renamed over it, so a read with no lock
// finds a whole one.
func (st *DoorState) write(file string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// readLog takes into st who's lines in the log at g.Path past st.Read, doorReadMax at most (a
// new state's from the first whole line within doorReadMax of the log's end): the read past
// there skipped, the next read starting at the log's end as this one found it.
func (g Log) readLog(st *DoorState, who DoorWho) error {
	f, gap, err := openLog(g.Path, os.O_RDONLY)
	switch {
	case errors.Is(err, fs.ErrNotExist) || gap:
		return nil
	case err != nil:
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	ino, size := inoOf(f), fi.Size()
	pos := st.Read
	var es []Entry
	switch {
	case pos.Ino == 0:
		pos = Position{Ino: ino, Offset: max(0, size-doorReadMax)}
	case pos.Ino != ino:
		// Rotated since: the rest of the file read, by its inode, then the new one's start.
		es = readOldUpTo(g.Path+".1", pos, doorReadMax)
		pos = Position{Ino: ino}
	}
	if size < pos.Offset {
		pos.Offset = 0
	}
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return err
	}
	more, n, err := readLines(io.LimitReader(f, doorReadMax), time.Time{}, false)
	if err != nil {
		return err
	}
	pos.Offset += n
	if size-st.Read.Offset > doorReadMax && st.Read.Ino == ino {
		pos.Offset = size
	}
	for _, e := range append(es, more...) {
		if e.Parsed && e.Open == "" && e.Pending == "" && who.owns(e.Line) {
			st.read(e.Line)
		}
	}
	st.Read = pos
	return nil
}

// readOldUpTo is the lines of old, the log's rotated file, past pos to its end, n bytes at most,
// where it is the file pos was read in.
func readOldUpTo(old string, pos Position, n int64) []Entry {
	f, err := openRegular(old, os.O_RDONLY)
	if err != nil {
		return nil
	}
	defer f.Close()
	if inoOf(f) != pos.Ino {
		return nil
	}
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return nil
	}
	es, _, _ := readLines(io.LimitReader(f, n), time.Time{}, true)
	return es
}

// DoorGaveUp is the mark a wait for a project's turn that ran out leaves beside its state, an
// empty file made with no lock: the project's next turn writes the lock-gave-up it could not
// (gaveUp) and removes it.
const DoorGaveUp = "gave-up"

// DoorTurn is one turn of who's lines, under its lock, which its caller holds and unlock lets
// go: l the turn's own line (nil for a flush's turn, which has none), the clock read once, the
// state in file read, the log read from where the state's read ended, a new hour started, the
// lines' fates decided (Fate), the state written, then one write of what the turn has for the
// log: the owed counts' lines first (flush of them at most, all for 0), then gaveUp where a wait
// that ran out left its mark (DoorGaveUp), then l or its not-written line; the mark removed once
// that write went through, then the lock let go and only then the log synced. A failure (the
// state's write, the log's) writes nothing more and counts the turn's lines unwritten; it is no
// cap. The fate is l's: written (or its not-written line), counted, or neither.
func (g Log) DoorTurn(file string, who DoorWho, caps DoorCaps, l *Line, gaveUp Line, flush int, unlock func()) (fate Fate, err error) {
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	now := g.now()
	st := ReadDoorState(file)
	st.Who = who
	if st.Hour == "" {
		st.Hour = now.UTC().Format(HourFormat)
	}
	if err := g.readLog(st, who); err != nil {
		g.unwritten(1)
		return FateWritten, err
	}
	g.unwritten(st.newHour(now.UTC().Format(HourFormat)))
	write := st.owedLines(flush)
	// place decides one line's fate over st, adding what it writes.
	place := func(l Line) (Fate, error) {
		if l.T == "" {
			l.T = Time(now)
		}
		cut, err := g.encoded(l, now)
		if err != nil {
			return FateWritten, err
		}
		f, turn := st.Fate(cut, caps, who)
		switch f {
		case FateCounted:
			st.count(turn, cut.T)
		case FateOver:
			turn.T = cut.T
			write = append(write, turn)
		default:
			write = append(write, cut)
		}
		return f, nil
	}
	mark := filepath.Join(filepath.Dir(file), DoorGaveUp)
	_, merr := os.Lstat(mark)
	marked := merr == nil
	if marked {
		gaveUp.T = ""
		if _, err := place(gaveUp); err != nil {
			g.unwritten(1)
			return FateWritten, err
		}
	}
	fate = FateWritten
	if l != nil {
		if fate, err = place(*l); err != nil {
			g.unwritten(1)
			return FateWritten, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		g.unwritten(len(write))
		return fate, err
	}
	if err := st.write(file); err != nil {
		g.unwritten(len(write))
		return fate, err
	}
	if g.ended("state") {
		return fate, nil
	}
	if len(write) == 0 {
		if marked {
			_ = os.Remove(mark)
		}
		return fate, nil
	}
	f, err := g.writeOnly(write, now)
	if err == nil && marked {
		_ = os.Remove(mark)
	}
	locked = false
	unlock()
	if errors.Is(err, errTurnCut) {
		return fate, nil
	}
	if err != nil {
		g.unwritten(len(write))
		return fate, err
	}
	if g.ended("append") {
		f.Close()
		return fate, nil
	}
	if g.test == nil || !g.test.noSync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		g.unwritten(len(write))
		return fate, err
	}
	if g.Unwritten != "" {
		_ = os.Remove(g.Unwritten)
	}
	return fate, nil
}

// errTurnCut is a test's turn ended inside its write (Log.ended's "cut").
var errTurnCut = errors.New("cut")

// now is g's clock: the system's, or a test's.
func (g Log) now() time.Time {
	if g.test != nil && g.test.clock != nil {
		return g.test.clock()
	}
	return time.Now()
}

// ended says whether a test ends the turn after step ("state": its state written; "cut": inside
// its write, half its bytes appended; "append": its lines appended, unsynced), as a door killed
// there would.
func (g Log) ended(step string) bool { return g.test != nil && g.test.endAt != nil && g.test.endAt(step) }

// encoded is l as Encode writes it at g's cap, read back: a key is read from the line as written,
// cut as it was cut.
func (g Log) encoded(l Line, now time.Time) (Line, error) {
	b, err := Encode(l, now, cmp.Or(g.Max, MaxLine))
	if err != nil {
		return Line{}, err
	}
	var cut Line
	if err := json.Unmarshal(b, &cut); err != nil {
		return Line{}, err
	}
	return cut, nil
}

// writeOnly appends ls to the log in one write, each encoded alone, and gives the file back
// unsynced, for its caller to sync once its lock is let go.
func (g Log) writeOnly(ls []Line, now time.Time) (*os.File, error) {
	var b []byte
	for _, l := range ls {
		line, err := Encode(l, now, cmp.Or(g.Max, MaxLine))
		if err != nil {
			g.unwritten(1)
			continue
		}
		b = append(b, line...)
	}
	f, err := openPast(g.Path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return nil, err
	}
	if g.ended("cut") {
		// A test's door killed inside its write: the bytes up to the cut, and no more.
		_, _ = f.Write(b[:len(b)/2])
		f.Close()
		return nil, errTurnCut
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// DoorPendingLines are the counts the projects' states under dir have not written yet, as
// PendingLines gives the deploy user's, read with no lock, writing nothing: a count owed whose
// line read holds already (written, not yet read back by a turn) left out.
func DoorPendingLines(dir string, read []Entry) []Pending {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	logged := map[string]bool{}
	for _, e := range read {
		if e.Parsed && e.Line.Count > 0 {
			logged[owedName(e.Line)] = true
		}
	}
	now := time.Now().UTC().Format(HourFormat)
	var ps []Pending
	for _, de := range des {
		if !de.IsDir() {
			continue
		}
		st := ReadDoorState(filepath.Join(dir, de.Name(), "state"))
		// A wait that ran out, its lock-gave-up not written yet, by the mark's time.
		if fi, err := os.Lstat(filepath.Join(dir, de.Name(), DoorGaveUp)); err == nil {
			l := DoorGaveUpLine(st.Who)
			l.T = Time(fi.ModTime())
			ps = append(ps, Pending{State: PendingDue, Line: l})
		}
		for _, m := range []map[string]*countEntry{st.Owed, st.Counts} {
			for _, name := range slices.Sorted(maps.Keys(m)) {
				e := m[name]
				if e == nil || e.Count == 0 {
					continue
				}
				l := e.countLine()
				if logged[owedName(l)] {
					continue
				}
				l.T = l.Last
				state := PendingDue
				if e.Hour == now {
					state = PendingSoFar
				}
				ps = append(ps, Pending{State: state, Line: l})
			}
		}
	}
	return ps
}

// DoorServerTurns is the name of the directory of the server's own lines from the door, under
// the door's turns': no project user's id or login can be it.
const DoorServerTurns = ".server"

// FlushDoorTurns writes what each project's state under dir owes the log (DoorTurn with no line
// of its own and no cap on what it owes), the states that owed the longest first, until until
// (none for the zero time), the oldest always: a state with nothing for the log is left alone, read with no lock,
// and a lock held is skipped, tried once and never waited for, a door stopped in its turn
// holding it. A directory live does not name (a project user since destroyed, or one a door
// past its sudo made again) is removed under its lock once its state owes and counts nothing;
// a live one stays, as does .server. only, where set, flushes that directory alone.
func (g Log) FlushDoorTurns(dir string, live func(name string) bool, only string, until time.Time) {
	if g.Path == "" || dir == "" {
		return
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	type turn struct {
		name   string
		st     *DoorState
		oldest string
	}
	var turns []turn
	for _, de := range des {
		name := de.Name()
		if !de.IsDir() || (only != "" && name != only) {
			continue
		}
		st := ReadDoorState(filepath.Join(dir, name, "state"))
		kept := name == DoorServerTurns || live(name)
		marked := hasMark(filepath.Join(dir, name))
		if st.Quiet(now) && !marked && (kept || !st.Empty()) {
			continue
		}
		turns = append(turns, turn{name, st, st.oldest()})
	}
	slices.SortFunc(turns, func(a, b turn) int { return cmp.Compare(a.oldest, b.oldest) })
	for i, t := range turns {
		// Past until, the sweep stops, having flushed the oldest at least: one that came late
		// still makes progress.
		if i > 0 && !until.IsZero() && time.Now().After(until) {
			return
		}
		d := filepath.Join(dir, t.name)
		lock, err := os.OpenFile(filepath.Join(d, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
		if err != nil {
			continue
		}
		if ok, err := tryLock(lock); err != nil || !ok {
			lock.Close()
			continue
		}
		file := filepath.Join(d, "state")
		gone := !(t.name == DoorServerTurns || live(t.name))
		if !t.st.Quiet(now) || hasMark(d) {
			who := ReadDoorState(file).Who
			_, _ = g.DoorTurn(file, who, DoorCaps{}, nil, DoorGaveUpLine(who), 0, func() {})
			if gone {
				// Read back what it wrote, so that a user gone owes nothing once it is in the log.
				_, _ = g.DoorTurn(file, who, DoorCaps{}, nil, DoorGaveUpLine(who), 0, func() {})
			}
		}
		if gone && ReadDoorState(file).Empty() && !hasMark(d) {
			_ = os.RemoveAll(d)
		}
		lock.Close()
	}
}

// hasMark says whether a wait for the turns in dir ran out since their last turn (DoorGaveUp).
func hasMark(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, DoorGaveUp))
	return err == nil
}

// DoorGaveUpLine is the lock-gave-up a mark of who's stands for (DoorGaveUp): its project's
// activity lock, no held, no asked.
func DoorGaveUpLine(who DoorWho) Line {
	return Line{Kind: KindLockGaveUp, Phase: PhaseNote, Lock: LockActivity, As: who.As, Project: who.Project}
}

// tryLock takes f's lock if it is free now: false, with no error, when another holds it.
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// oldest is the hour of the oldest count st owes or only counts, "" for none.
func (st *DoorState) oldest() string {
	var hours []string
	for _, m := range []map[string]*countEntry{st.Owed, st.Counts} {
		for _, e := range m {
			if e != nil && e.Count > 0 {
				hours = append(hours, e.Hour)
			}
		}
	}
	if len(hours) == 0 {
		return ""
	}
	return slices.Min(hours)
}
