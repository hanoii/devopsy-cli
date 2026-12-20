package activity

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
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
	// Who is whose lines it counts, under which caps, and the project's level (a mark's line's
	// env), as the last turn had them: a flush of a user no longer live knows only these.
	Who    DoorWho                `json:"who"`
	Caps   DoorCaps               `json:"caps"`
	Level  string                 `json:"level,omitempty"`
	Read   Position               `json:"read"`
	Hour   string                 `json:"hour"`
	Sorts  map[string]*doorSort   `json:"sorts,omitempty"`
	Counts map[string]*countEntry `json:"counts,omitempty"`
	Owed   map[string]*countEntry `json:"owed,omitempty"`
	// marks are the times of the marks whose lines a turn read in the log (isMarkLine's last),
	// never saved: a taken mark among them is written already (holdsMark).
	marks map[string]bool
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

// doorKey is l's count key at the door, false where it counts none: countedKey's, only where that
// key's count's line, its count at its longest, encoded alone at MaxDoorLine, reads back as the
// key still, with its hour and its last (paysFor). A key that does not fit so would make a count
// no read could pay, appended again at every turn: such a line is counted under none, written
// each time under its cap key and its sort's total as an uncounted kind's is. Whose the line is
// (as, project) and whether it is a claim are the key's whatever its kind's key holds: a count
// the door keeps is its user's, as its first line was. Fate, spend and capKey read keys through
// it alone.
func doorKey(l Line) (Line, bool) {
	key, counted := countedKey(l)
	if !counted {
		return Line{}, false
	}
	key.As, key.Project, key.Claim = l.As, l.Project, l.Claim
	longest := &countEntry{Line: key, Hour: doorKeyHour, Count: math.MaxInt64, Last: doorKeyLast}
	back, ok := encodedBack(longest.countLine(), MaxDoorLine)
	if !ok || owedName(back) != countKey(key)+" "+doorKeyHour || back.Count != math.MaxInt64 || back.Last != doorKeyLast {
		return Line{}, false
	}
	return key, true
}

// doorKeyHour and doorKeyLast are an hour and a time as long as any: a count's line's are fixed
// in length (HourFormat, TimeFormat).
var (
	doorKeyHour = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Format(HourFormat)
	doorKeyLast = Time(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
)

// encodedBack is l as Encode writes it at max, read back from its bytes, false where it does not
// encode or read.
func encodedBack(l Line, max int) (Line, bool) {
	b, err := Encode(l, time.Time{}, max)
	if err != nil {
		return Line{}, false
	}
	var back Line
	return back, json.Unmarshal(b, &back) == nil
}

// capKey is l's cap key: its kind, its environment and whether it is a counted one (doorKey).
func capKey(l Line) string {
	_, counted := doorKey(l)
	b, _ := json.Marshal(struct {
		Kind, Env string
		Counted   bool
	}{l.Kind, l.Env, counted})
	return string(b)
}

// overKey is the not-written line l counts under past a cap (env its environment) or a total
// (env ""), as its count key (KindNotWritten's): its kind, and for a fact its verb or class,
// whose; never a claimed field. One of no environment names its project (for), whose lines it
// stands for in any of its environments.
func overKey(l Line, env string) Line {
	k := Line{Kind: KindNotWritten, Phase: PhaseNote, Env: env, Capped: l.Kind, As: l.As, Project: l.Project, Claim: l.Claim}
	if env == "" {
		k.For, _, _ = strings.Cut(l.Env, "/")
	}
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
	key, counted := doorKey(l)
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
	if isMarkLine(l) && l.Last != "" {
		if st.marks == nil {
			st.marks = map[string]bool{}
		}
		st.marks[l.Last] = true
	}
	if l.Count > 0 || l.Hour != "" {
		if name, ok := st.paidBy(l); ok {
			delete(st.Owed, name)
		}
		return
	}
	when, ok := l.When()
	if !ok || when.UTC().Format(HourFormat) != st.Hour {
		return
	}
	st.spend(l)
}

// spend takes l, a line in the log (or one its turn writes), into its sort: a not-written one
// makes its over key, any other spends its sort's total and its cap key's, and makes its count
// key.
func (st *DoorState) spend(l Line) {
	s := st.sort(sortOf(l))
	if l.Kind == KindNotWritten {
		key, _ := countedKey(l)
		s.Over[countKey(key)] = true
		return
	}
	s.Total++
	s.Caps[capKey(l)]++
	if key, counted := doorKey(l); counted {
		s.Made[countKey(key)] = true
	}
}

// sortsCopy is a copy of st's sorts, for a turn's tally (DoorTurn) to spend on and leave unsaved.
func (st *DoorState) sortsCopy() map[string]*doorSort {
	if st.Sorts == nil {
		return nil
	}
	c := make(map[string]*doorSort, len(st.Sorts))
	for name, s := range st.Sorts {
		if s != nil {
			c[name] = &doorSort{Total: s.Total, Caps: maps.Clone(s.Caps), Made: maps.Clone(s.Made), Over: maps.Clone(s.Over)}
		}
	}
	return c
}

// paidBy is the name of the count st owes that l, a count's line of its project's, pays: the
// one owed under l's key and hour, of l's count and last; false where l pays none.
func (st *DoorState) paidBy(l Line) (string, bool) {
	name := owedName(l)
	e := st.Owed[name]
	return name, e != nil && e.Count == l.Count && e.Last == l.Last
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

// owedLines are the lines st owes, the oldest first, n at most (all where n is 0), with the
// names they are owed under.
func (st *DoorState) owedLines(n int) ([]Line, []string) {
	names := slices.Collect(maps.Keys(st.Owed))
	slices.SortFunc(names, func(a, b string) int {
		x, y := st.Owed[a], st.Owed[b]
		return cmp.Or(cmp.Compare(x.Hour, y.Hour), cmp.Compare(x.Last, y.Last), cmp.Compare(a, b))
	})
	if n > 0 && len(names) > n {
		names = names[:n]
	}
	ls := make([]Line, 0, len(names))
	for _, name := range names {
		ls = append(ls, st.Owed[name].countLine())
	}
	return ls, names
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

// write replaces file with st whole: its one temporary file (doorStateTemp), written anew and
// renamed over it under the project's lock, so a read with no lock finds a whole one and a door
// ended between the two leaves only that file, which the next turn writes over.
func (st *DoorState) write(file string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(file), doorStateTemp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// doorStateTemp is the name of a state's temporary file, beside it.
const doorStateTemp = ".state.tmp"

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
	began := pos.Offset
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return err
	}
	more, n, err := readLines(io.LimitReader(f, doorReadMax), time.Time{}, false)
	if err != nil {
		return err
	}
	pos.Offset += n
	// Judged by where this read began (a new file's start after a rotation): a read that stopped
	// short of the log's end would start the next one where the project's own next line is not.
	if size-began > doorReadMax {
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

// DoorGaveUpTaken is a mark a turn took (DoorGaveUp, renamed under the lock), removed once its
// line's write is checked: a turn ended first leaves it for the next.
const DoorGaveUpTaken = "gave-up.taken"

// DoorTurn is one turn of who's lines, under its lock, which its caller holds and unlock lets
// go: l the turn's own line (nil for a flush's turn, which has none). The clock read once, the
// state in file read, the log read from where the state's read ended (a count's line found
// there paying what the state owes for it), a new hour started; the lines' fates decided (Fate)
// over one tally of the turn's, which each line it writes spends and which is never saved; what
// the turn has for the log encoded, an owed count's line kept only where a read of its bytes
// would pay it (the rest counted unwritten and dropped): the owed counts' lines first (flush of
// them at most, all for 0), then gaveUp where a wait that ran out left its mark (DoorGaveUp),
// then l or its not-written line. Then the state written, the log opened and appended in one
// write, the write checked (every byte taken, and the file written the one the log's path names
// still), the counts whose lines went taken off and the state written a second time, the mark
// removed, the lock let go, and the log synced. Until that second write the counts are owed: a
// door ended anywhere leaves a count in its state or its line in the log, never neither.
//
// A failure (the log's read, the state's first write, the log's open, write, check or sync)
// takes nothing off, and counts unwritten the turn's own line alone, whatever its fate, with
// the project's sign (DoorUnwrote); it is no cap. A turn that wrote its state ends that sign
// where the log is shown to take a write: by lines of its own written and checked, or with none
// to write by the log opening to append on a filesystem with room for a line (logTakes). The
// fate is l's: written (or its not-written line), counted, or neither.
func (g Log) DoorTurn(file string, who DoorWho, caps DoorCaps, l *Line, gaveUp Line, flush int, unlock func()) (fate Fate, err error) {
	locked := true
	letGo := func() {
		if locked {
			locked = false
			unlock()
		}
	}
	defer letGo()
	own := 0
	if l != nil {
		own = 1
	}
	failed := func(f Fate, err error) (Fate, error) {
		g.DoorUnwrote(file, own)
		return f, err
	}
	now := g.now()
	max := cmp.Or(g.Max, MaxLine)
	st := ReadDoorState(file)
	st.Who, st.Caps = who, caps
	if gaveUp.Env != "" {
		st.Level = gaveUp.Env
	}
	if st.Hour == "" {
		st.Hour = now.UTC().Format(HourFormat)
	}
	if err := g.readLog(st, who); err != nil {
		return failed(FateWritten, err)
	}
	g.unwritten(st.newHour(now.UTC().Format(HourFormat)))
	owedLs, owedNames := st.owedLines(flush)
	var write []Line
	// The turn's tally: what its lines spend, decided over and never saved, since a place is
	// spent only by a line the log holds, which the next turn reads.
	saved := st.sortsCopy()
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
			// A mark's count keeps the mark's time as its last (its line's Last).
			st.count(turn, cmp.Or(cut.Last, cut.T))
		case FateOver:
			// The request's own line, the first past its cap, names the request as its line
			// does; its count's line, standing for every one after it, names none. A mark's keeps
			// the mark's time.
			turn.T, turn.User, turn.Pid, turn.Boot, turn.Op, turn.Last = cut.T, cut.User, cut.Pid, cut.Boot, cut.Op, cut.Last
			write = append(write, turn)
			st.spend(turn)
		default:
			write = append(write, cut)
			st.spend(cut)
		}
		return f, nil
	}
	// A mark is taken by a rename to the turn's own name, under the lock: a wait that runs out
	// while this turn holds the lock makes a new mark, which this turn leaves for the next. A
	// taken mark a turn ended before removing goes first where its line is written already (read
	// in the log, or counted in the state), else it is this turn's to write, and a new mark is
	// taken only where none is left: a rename onto it would lose its time, its row then paid by
	// no line.
	mark := filepath.Join(filepath.Dir(file), DoorGaveUpTaken)
	if fi, err := os.Lstat(mark); err == nil && st.holdsMark(Time(fi.ModTime())) {
		_ = os.Remove(mark)
	}
	if _, err := os.Lstat(mark); errors.Is(err, fs.ErrNotExist) {
		_ = os.Rename(filepath.Join(filepath.Dir(file), DoorGaveUp), mark)
	}
	mfi, merr := os.Lstat(mark)
	marked := merr == nil
	if marked {
		// The mark stands for however many waits ran out, none of them this turn's: its line
		// names no process or invocation, as a count's line names none. Its last is the mark's
		// own time, which a read's row of that mark pays by (pays), whatever line stands for it.
		gaveUp.T, gaveUp.Op, gaveUp.Pid, gaveUp.Boot = "", "", 0, ""
		gaveUp.Last = Time(mfi.ModTime())
		if _, err := place(gaveUp); err != nil {
			return failed(FateWritten, err)
		}
	}
	fate = FateWritten
	if l != nil {
		if fate, err = place(*l); err != nil {
			return failed(FateWritten, err)
		}
	}
	st.Sorts = saved
	// Everything for the log encoded before the state is written: an owed count's line kept only
	// where a read of its bytes would pay it, else it would be owed and appended at every turn.
	var b []byte
	var paid []string
	for i, ol := range owedLs {
		line, err := Encode(ol, now, max)
		var back Line
		if err == nil {
			err = json.Unmarshal(line, &back)
		}
		if name, pays := st.paidBy(back); err != nil || !pays || name != owedNames[i] || !who.owns(back) {
			g.unwritten(1)
			delete(st.Owed, owedNames[i])
			continue
		}
		b = append(b, line...)
		paid = append(paid, owedNames[i])
	}
	for _, wl := range write {
		line, err := Encode(wl, now, max)
		if err != nil {
			g.unwritten(1)
			continue
		}
		b = append(b, line...)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return failed(fate, err)
	}
	if err := st.write(file); err != nil {
		return failed(fate, err)
	}
	if g.ended("state") {
		return fate, nil
	}
	if len(b) == 0 {
		if marked {
			_ = os.Remove(mark)
		}
		// Ended under the lock: a turn of the project's that fails once it is let go leaves its
		// sign, which no turn before it removes.
		if g.logTakes() {
			_ = os.Remove(doorSignOf(file))
		}
		return fate, nil
	}
	// The log opened last, right before its write: a rotation falls between the two only by a
	// caller's doing, or once in a great while, and the check below sees it.
	f, err := openPast(g.Path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return failed(fate, err)
	}
	defer f.Close()
	if g.ended("open") {
		return fate, nil
	}
	if g.ended("cut") {
		// A test's door killed inside its write: the bytes up to the cut, and no more.
		_, _ = f.Write(b[:len(b)/2])
		return fate, nil
	}
	if err := g.wrote(f, b); err != nil {
		return failed(fate, err)
	}
	if g.ended("written") {
		return fate, nil
	}
	// Written and checked: the counts whose lines went taken off, by the turn that knows it.
	if len(paid) > 0 {
		for _, name := range paid {
			delete(st.Owed, name)
		}
		// A second write refused leaves them owed, their lines written: written again later.
		_ = st.write(file)
	}
	if marked {
		_ = os.Remove(mark)
	}
	// The sign and the server's count ended under the lock, as above; a sync that fails after
	// raises them again.
	if g.Unwritten != "" {
		_ = os.Remove(g.Unwritten)
	}
	_ = os.Remove(doorSignOf(file))
	letGo()
	if g.ended("append") {
		return fate, nil
	}
	if g.test == nil || !g.test.noSync {
		if err := f.Sync(); err != nil {
			return failed(fate, err)
		}
	}
	return fate, nil
}

// errNotInTheLog is a turn's write that went to a file the log's path no longer names (rotated
// and removed under it), or took fewer bytes than it was given: its lines are not taken.
var errNotInTheLog = errors.New("the lines went to no file of the log's")

// logFile is the log opened for appending, as a turn writes and checks it.
type logFile interface {
	Write([]byte) (int, error)
	Stat() (os.FileInfo, error)
}

// wrote writes b to f, the log opened for appending, in one write, and checks it: every byte
// taken, and f the file the log's path names (os.SameFile).
func (g Log) wrote(f logFile, b []byte) error {
	n, err := f.Write(b)
	if err != nil {
		return err
	}
	if n < len(b) {
		return fmt.Errorf("%w: %d bytes of %d taken", errNotInTheLog, n, len(b))
	}
	wrote, err := f.Stat()
	if err != nil {
		return err
	}
	if now, err := os.Stat(g.Path); err != nil || !os.SameFile(wrote, now) {
		return errNotInTheLog
	}
	return nil
}

// logTakes says whether the log takes a write as far as can be seen with none: it opens to
// append, and its filesystem has room for a line for a user that is not root. No line is
// written to try: W0016 has none.
func (g Log) logTakes() bool {
	f, err := openPast(g.Path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return false
	}
	defer f.Close()
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &fs); err != nil {
		return false
	}
	return bytesFor(fs, cmp.Or(g.Max, MaxLine))
}

// bytesFor says whether fs has room for n bytes for a user that is not root.
func bytesFor(fs syscall.Statfs_t, n int) bool {
	return uint64(fs.Bavail)*uint64(fs.Bsize) >= uint64(n)
}

// HasRoom says whether the filesystem that holds path has room for a line and a file, as a
// turn needs (a line for the log, its state's temporary file): bytes for a line for a user
// that is not root, and an inode where it counts them; true where statfs cannot tell, so a
// fix never sends to a disk it did not see full.
func HasRoom(path string) bool {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return true
	}
	return bytesFor(fs, MaxLine) && (fs.Files == 0 || fs.Ffree > 0)
}

// DoorUnwrote counts n lines of the project whose state is file the log did not take
// (Unwritten), and leaves the project's sign (doorSignOf), its own and apart from Unwritten,
// which a line of anyone else's removes: W0016 is said while the sign is there.
func (g Log) DoorUnwrote(file string, n int) {
	g.unwritten(n)
	if f, err := os.OpenFile(doorSignOf(file), os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600); err == nil {
		f.Close()
	}
}

// DoorSignSuffix ends the name of a project's sign (doorSignOf), beside its directory.
const DoorSignSuffix = ".unwritten"

// doorSignOf is the sign of the project whose state is file: a file beside its directory, named
// for it, so that a directory the flush removes leaves it.
func doorSignOf(file string) string { return filepath.Dir(file) + DoorSignSuffix }

// DoorSigns are the projects' directories' names under dir with a sign (DoorUnwrote): each a
// project whose last line the log or its state did not take.
func DoorSigns(dir string) []string {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range des {
		if name, ok := strings.CutSuffix(de.Name(), DoorSignSuffix); ok && de.Type().IsRegular() {
			names = append(names, name)
		}
	}
	return names
}

// DoorTakesFiles says whether dir, the door's turns' directory, takes a file now: a block written
// and synced, then removed. Its error is what keeps every project's state from being written
// there (a disk full, no inode left), which no sign can record.
func DoorTakesFiles(dir string) error {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(make([]byte, 4096))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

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
func (g Log) ended(step string) bool {
	return g.test != nil && g.test.endAt != nil && g.test.endAt(step)
}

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

// DoorPendingLines are the counts the projects' states under dir have not written yet, as
// PendingLines gives the deploy user's, read with no lock, writing nothing, each owner's
// (DoorOwnerOf): a count whose line read holds (owed and written both, its door ended between
// the two) left out, and a mark of a directory nobody owns no row.
func DoorPendingLines(dir string, owners DoorOwners, read []Entry) []Pending {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	logged := paidKeys(read)
	var ps []Pending
	for _, de := range des {
		if de.IsDir() {
			ps = append(ps, doorPendingOf(dir, de.Name(), owners, logged, time.Time{})...)
		}
	}
	return ps
}

// DoorPendingOf are DoorPendingLines' of the turns' directory name under dir alone, of the hours
// since reaches (none before it for the zero time), and its mark's where its time is since.
func DoorPendingOf(dir, name string, owners DoorOwners, read []Entry, since time.Time) []Pending {
	return doorPendingOf(dir, name, owners, paidKeys(read), since)
}

// Unpaid are ps, a read's one look at its project's state (counts not yet written and a mark),
// less the rows a line of read pays (Pays): written meanwhile, they show as those lines.
func Unpaid(ps []Pending, read []Entry) []Pending {
	return slices.DeleteFunc(slices.Clone(ps), func(p Pending) bool {
		return slices.ContainsFunc(read, func(e Entry) bool { return e.Parsed && pays(p, e.Line) })
	})
}

// Pays says whether l, a line a read's scan read, pays one of ps's rows (pays).
func Pays(ps []Pending, l Line) bool {
	return slices.ContainsFunc(ps, func(p Pending) bool { return pays(p, l) })
}

// pays says whether l, a line read, pays p, a row looked at: a count's line the row of its own
// name (owedName: its key and its hour), whatever either's count, the line being what was
// written; a mark's row (one per mark file) by identity, the mark's own time in the line's last
// (DoorTurn): its project's lock-gave-up on its turns' lock that is no claim, or the not-written
// line or count standing for it past its cap.
func pays(p Pending, l Line) bool {
	if p.Line.Count > 0 {
		return l.Count > 0 && owedName(p.Line) == owedName(l)
	}
	return p.Line.Kind == KindLockGaveUp && p.Line.Last != "" && l.Last == p.Line.Last && isMarkLine(l) && l.Project == p.Line.Project && l.As == p.Line.As
}

// isMarkLine says whether l stands for a mark of a project's (DoorTurn), its time in its last:
// a lock-gave-up on the project's activity lock that is no claim, or the not-written line or
// count capping one.
func isMarkLine(l Line) bool {
	switch {
	case l.Claim:
		return false
	case l.Kind == KindLockGaveUp:
		return l.Lock == LockActivity
	case l.Kind == KindNotWritten:
		return l.Capped == KindLockGaveUp
	}
	return false
}

// holdsMark says whether the line of the mark made at last is written already: read in the log
// by this turn (read), or counted in st, a count's last being its mark's.
func (st *DoorState) holdsMark(last string) bool {
	if st.marks[last] {
		return true
	}
	for _, m := range []map[string]*countEntry{st.Counts, st.Owed} {
		for _, e := range m {
			if e != nil && e.Last == last && isMarkLine(e.Line) {
				return true
			}
		}
	}
	return false
}

// DoorReadSuffix names a project's read lock beside its turns' directory, by its id
// (<id>.read): a file the turns' removal leaves, collected once its user is no live one
// (CollectReadLocks).
const DoorReadSuffix = ".read"

// CollectReadLocks removes each read lock under dir (DoorReadSuffix) of no live user's
// (DoorOwnerOf), only's alone where set, none with no owners, under the lock itself, tried once
// and a held one left: one left by a destroy cut or failed past its id, or made again by a read
// that took it after its user went.
func CollectReadLocks(dir string, owners DoorOwners, only string) {
	// With no owners known, no user reads as live: collect nothing.
	if owners == nil {
		return
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range des {
		name, ok := strings.CutSuffix(de.Name(), DoorReadSuffix)
		if !ok || !de.Type().IsRegular() || only != "" && name != only {
			continue
		}
		if _, live, _ := DoorOwnerOf(dir, name, owners); live {
			continue
		}
		// Held, it is a read under way (its user added since owners was read): left for a later
		// collect, never removed under a read, which would let a second run beside it.
		lock, err := pathlock.TakeOnce(filepath.Join(dir, de.Name()), syscall.LOCK_EX, errFlushHeld)
		if err != nil {
			continue
		}
		_ = os.Remove(filepath.Join(dir, de.Name()))
		lock.Close()
	}
}

// paidKeys are the keys the count lines of read pay by (paidKey).
func paidKeys(read []Entry) map[string]bool {
	logged := map[string]bool{}
	for _, e := range read {
		if e.Parsed && e.Line.Count > 0 {
			logged[paidKey(e.Line)] = true
		}
	}
	return logged
}

// doorPendingOf is DoorPendingOf, logged the keys the read's count lines pay by.
func doorPendingOf(dir, name string, owners DoorOwners, logged map[string]bool, since time.Time) []Pending {
	now := time.Now().UTC().Format(HourFormat)
	var ps []Pending
	st := ReadDoorState(filepath.Join(dir, name, "state"))
	// A wait that ran out, its lock-gave-up not written yet: a row per mark file, by its time,
	// which its line carries as its last (DoorTurn) and pays it by (pays).
	for _, mark := range []string{DoorGaveUpTaken, DoorGaveUp} {
		fi, err := os.Lstat(filepath.Join(dir, name, mark))
		if err != nil || fi.ModTime().Before(since) {
			continue
		}
		if o, _, known := DoorOwnerOf(dir, name, owners); known {
			l := DoorGaveUpLine(o.Who)
			l.Env, l.T, l.Last = o.Level, Time(fi.ModTime()), Time(fi.ModTime())
			ps = append(ps, Pending{State: PendingDue, Line: l})
		}
	}
	for _, m := range []map[string]*countEntry{st.Owed, st.Counts} {
		for _, key := range slices.Sorted(maps.Keys(m)) {
			e := m[key]
			if e == nil || e.Count == 0 {
				continue
			}
			// An hour whose end is before since is none of the read's.
			if h, err := time.Parse(HourFormat, e.Hour); err == nil && h.Add(time.Hour).Before(since) {
				continue
			}
			l := e.countLine()
			if logged[paidKey(l)] {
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
	return ps
}

// paidKey is what a count's line l pays by: the name it is owed under, its count and its last.
func paidKey(l Line) string { return fmt.Sprintf("%s|%d|%s", owedName(l), l.Count, l.Last) }

// DoorServerTurns is the name of the directory of the server's own lines from the door, under
// the door's turns': no project user's id or login can be it.
const DoorServerTurns = ".server"

// DoorOwner is whose a project's turns' directory is, from what names it (the live users' list,
// the user's entry): whose lines its state counts, under which caps, and the project's level, a
// mark's line's env. Gone, for one named as gone (a drop's own user, read before its removal).
type DoorOwner struct {
	Who   DoorWho
	Caps  DoorCaps
	Level string
	Gone  bool
}

// DoorOwners names the owner of a turns' directory by its name, false for one it does not name.
type DoorOwners func(name string) (DoorOwner, bool)

// DoorOwnerOf is whose the turns' directory name under dir is, said in one place for a flush's
// turn, a pending row and W0016's names: .server the server's; what owners names; else its
// state's last owner, where that state names the directory; else nobody's, known false. live
// says owners names it as a user there is.
func DoorOwnerOf(dir, name string, owners DoorOwners) (o DoorOwner, live, known bool) {
	if name == DoorServerTurns {
		return DoorOwner{Who: DoorWho{Server: true}}, true, true
	}
	if owners != nil {
		if o, ok := owners(name); ok {
			return o, !o.Gone, true
		}
	}
	st := ReadDoorState(filepath.Join(dir, name, "state"))
	if w := st.Who; w.As != "" && !w.Server && cmp.Or(w.Project, w.As) == name {
		return DoorOwner{Who: w, Caps: st.Caps, Level: st.Level, Gone: true}, false, true
	}
	return DoorOwner{}, false, false
}

// errFlushHeld is a lock the flush found held, tried once.
var errFlushHeld = errors.New("held")

// FlushDoorTurns turns, as the deploy user, each project's state under dir that has something
// for the log, or a sign to end (DoorTurn with no line of its own): the states that owed the
// longest first, until until (none for the zero time), the oldest always, each lock tried once
// and a held one skipped, a door stopped in its turn holding it. A state with nothing for the
// log and no sign of a live user's is left alone, read with no lock. Each turn is its owner's
// (DoorOwnerOf), under its caps, a mark's line filled by stamp (the flushing process's login) at
// the project's level; a live user's sign makes its state one the flush turns,
// quiet or not, its directory made where it is not there: the turn is the probe that ends it.
// A directory of no live user's is removed under its lock, with its sign, once its state owes
// and counts nothing and holds no mark, in the flush whose turn's write was checked, and at once
// where nobody owns it, never turned; a sign that no live user and no directory holds is
// removed, and so is a read lock (CollectReadLocks). only, where set, flushes that name alone.
func (g Log) FlushDoorTurns(dir string, owners DoorOwners, stamp func(*Line), only string, until time.Time) {
	if g.Path == "" || dir == "" {
		return
	}
	CollectReadLocks(dir, owners, only)
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	names := map[string]bool{}
	signed := map[string]bool{}
	for _, de := range des {
		if de.IsDir() {
			names[de.Name()] = true
		}
	}
	for _, name := range DoorSigns(dir) {
		signed[name] = true
	}
	type turn struct {
		name               string
		st                 *DoorState
		oldest             string
		owner              DoorOwner
		live, known, isDir bool
	}
	var turns []turn
	for _, name := range slices.Sorted(maps.Keys(mergeKeys(names, signed))) {
		if only != "" && name != only {
			continue
		}
		t := turn{name: name, isDir: names[name]}
		t.owner, t.live, t.known = DoorOwnerOf(dir, name, owners)
		if !t.isDir {
			// A sign alone: a live user's turned, any other's removed.
			if !t.live {
				_ = os.Remove(filepath.Join(dir, name+DoorSignSuffix))
				continue
			}
		}
		t.st = ReadDoorState(filepath.Join(dir, name, "state"))
		t.oldest = t.st.oldest()
		if t.st.Quiet(now) && !hasMark(filepath.Join(dir, name)) && !(t.live && signed[name]) && (t.live || !t.st.Empty()) {
			continue
		}
		turns = append(turns, t)
	}
	slices.SortFunc(turns, func(a, b turn) int { return cmp.Compare(a.oldest, b.oldest) })
	for i, t := range turns {
		// Past until, the sweep stops, having flushed the oldest at least: one that came late
		// still makes progress.
		if i > 0 && !until.IsZero() && time.Now().After(until) {
			return
		}
		d := filepath.Join(dir, t.name)
		file := filepath.Join(d, "state")
		if !t.isDir {
			if err := os.MkdirAll(d, 0o700); err != nil {
				continue
			}
		}
		lock, err := pathlock.TakeOnce(filepath.Join(d, "lock"), syscall.LOCK_EX, errFlushHeld)
		if err != nil {
			continue
		}
		if t.known && (!t.st.Quiet(now) || hasMark(d) || t.live && signed[t.name]) {
			caps := t.owner.Caps
			if caps == (DoorCaps{}) {
				caps = DoorCapsOf(0)
			}
			gaveUp := DoorGaveUpLine(t.owner.Who)
			gaveUp.Env = t.owner.Level
			if stamp != nil {
				stamp(&gaveUp)
			}
			_, _ = g.DoorTurn(file, t.owner.Who, caps, nil, gaveUp, 0, func() {})
		}
		if !t.live && (!t.known || ReadDoorState(file).Empty() && !hasMark(d)) {
			_ = os.RemoveAll(d)
			_ = os.Remove(doorSignOf(file))
		}
		_ = lock.Close()
	}
}

// mergeKeys is a and b's keys as one set.
func mergeKeys(a, b map[string]bool) map[string]bool {
	m := maps.Clone(a)
	maps.Copy(m, b)
	return m
}

// hasMark says whether a wait for the turns in dir ran out since their last turn: a mark taken
// by a turn not yet written (DoorGaveUpTaken), or one left since (DoorGaveUp).
func hasMark(dir string) bool {
	for _, name := range []string{DoorGaveUpTaken, DoorGaveUp} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// DoorGaveUpLine is the lock-gave-up a mark of who's stands for (DoorGaveUp): its project's
// activity lock, no held, no asked.
func DoorGaveUpLine(who DoorWho) Line {
	return Line{Kind: KindLockGaveUp, Phase: PhaseNote, Lock: LockActivity, As: who.As, Project: who.Project}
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
