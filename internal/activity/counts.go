package activity

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
)

// HourFormat is a counted line's Hour: the start of the clock hour its count is of, RFC 3339 in
// UTC.
const HourFormat = "2006-01-02T15:00:00Z"

// MaxCounted caps the keys the counter's file holds once its past hours went: a new key past it
// is written in full, uncounted, so the file stays small whatever runs.
const MaxCounted = 1000

// counts is the counter's file: each key (countKey) with its entry.
type counts map[string]*countEntry

// countEntry is one key's count in its hour: the key's fields (Line), the hour, how many more
// than the first ran in it, the last one's time, and whether its line is owed, counted unwritten
// once already at a flush the log did not take (flushPast).
type countEntry struct {
	Line  Line   `json:"line"`
	Hour  string `json:"hour"`
	Count int    `json:"count,omitempty"`
	Last  string `json:"last,omitempty"`
	Owed  bool   `json:"owed,omitempty"`
	// Ino is the log's file a door's turn wrote the count's line to (its inode), 0 while none
	// did: an owed count written is never written again (DoorState.settle).
	Ino uint64 `json:"ino,omitempty"`
}

// countLine is the line e's count is written as: the key's fields with its count, hour and last.
func (e *countEntry) countLine() Line {
	l := e.Line
	l.Count, l.Hour, l.Last = e.Count, e.Hour, e.Last
	return l
}

// countKey is a key's name in the file: its fields as JSON.
func countKey(key Line) string {
	b, _ := json.Marshal(key)
	return string(b)
}

// AppendCounted appends l as Append does, unless its kind counts it (Kind.CountKey): then the
// first line of its key in a clock hour (UTC) is written in full and the next ones only counted
// in the Counts file, each key's count written as a line of its own (its fields, Count, Hour,
// Last) once its hour is no longer the running one, by the next call of any key or by Flush.
//
// The file is locked by itself, tried once and never waited for, and rewritten in place under
// that lock with one write from its start, then cut to its length, never renamed: a rename
// leaves a second writer holding the lock of a file no longer there. A file that does not
// parse is an empty one. Every call flushes the past hours first (one Append of all their
// lines), then tests MaxCounted, then counts; the log is written before the file in both, so
// a stop between them writes a line twice and never loses one. Where the lock is not got, the
// file is full, or there is none, the line is written in full: the counter never delays and
// never loses a line.
func (g Log) AppendCounted(l Line) { g.appendCounted(l, time.Now()) }

// appendCounted is AppendCounted at now.
func (g Log) appendCounted(l Line, now time.Time) {
	if g.Path == "" {
		return
	}
	key, counted := countedKey(l)
	if !counted || g.Counts == "" {
		g.Append(l)
		return
	}
	f, c, ok := g.lockCounts()
	if !ok {
		g.Append(l)
		return
	}
	defer pathlock.Release(f)
	hour := now.UTC().Format(HourFormat)
	changed := g.flushPast(c, hour)
	name := countKey(key)
	e, have := c[name]
	switch {
	case have && e.Hour != hour:
		// Its past hour's count not yet taken (flushPast): kept under its hour's name, owed, and
		// this run the first of its own hour.
		c[name+" "+e.Hour] = e
		delete(c, name)
		if g.Append(l) {
			c[name] = &countEntry{Line: key, Hour: hour}
		}
		changed = true
	case have:
		if l.T == "" {
			l.T = Time(now)
		}
		e.Count++
		e.Last = l.T
		changed = true
	case len(c) >= MaxCounted:
		g.Append(l)
	default:
		// Counted from its first line on only once the log took that line: one it did not is
		// written in full again by the next run.
		if g.Append(l) {
			c[name] = &countEntry{Line: key, Hour: hour}
			changed = true
		}
	}
	if changed {
		g.writeCounts(f, c)
	}
}

// Flush writes every count of a past hour in the Counts file, as AppendCounted's next call
// would: the sweep's, so a server where nothing counted runs again still has its counts written.
func (g Log) Flush() { g.flush(time.Now()) }

// flush is Flush at now.
func (g Log) flush(now time.Time) {
	if g.Path == "" || g.Counts == "" {
		return
	}
	f, c, ok := g.lockCounts()
	if !ok {
		return
	}
	defer pathlock.Release(f)
	if g.flushPast(c, now.UTC().Format(HourFormat)) {
		g.writeCounts(f, c)
	}
}

// countedKey is l's count key, by its kind's entry in the registry, false where it is not
// counted.
func countedKey(l Line) (Line, bool) {
	k, ok := KindOf(l.Kind)
	if !ok || k.CountKey == nil {
		return Line{}, false
	}
	return k.CountKey(l)
}

// lockCounts opens the Counts file and takes its lock, tried once, with what it holds: an empty
// map for a file that does not parse. False where it cannot be opened or its lock is held. Its
// caller lets it go with pathlock.Release, never a close alone, which a fork in flight would
// leave held.
func (g Log) lockCounts() (*os.File, counts, bool) {
	f, err := os.OpenFile(g.Counts, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, nil, false
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, false
	}
	if ok, err := pathlock.TryFlock(f, syscall.LOCK_EX); err != nil || !ok {
		f.Close()
		return nil, nil, false
	}
	b, _ := io.ReadAll(f)
	return f, parseCounts(b), true
}

// parseCounts is the counter's file's bytes as its map, an empty one where they do not parse.
func parseCounts(b []byte) counts {
	c := counts{}
	if len(b) > 0 && json.Unmarshal(b, &c) != nil {
		return counts{}
	}
	for k, e := range c {
		if e == nil {
			delete(c, k)
		}
	}
	return c
}

// flushPast appends the count line of every entry in c whose hour is not hour, the running one,
// in one write, then drops those entries once the log took them, else keeps them owed for the
// next flush, each counted unwritten at the first flush that did not take it alone
// (appendOwed); an entry counted once has no line, and goes. Whether c changed.
func (g Log) flushPast(c counts, hour string) bool {
	var names []string
	for name, e := range c {
		if e.Hour != hour {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return false
	}
	// The owed first, in order: appendOwed counts none of them again.
	slices.SortFunc(names, func(a, b string) int {
		if c[a].Owed != c[b].Owed {
			if c[a].Owed {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	var ls []Line
	owed := 0
	for _, name := range names {
		if e := c[name]; e.Count > 0 {
			ls = append(ls, e.countLine())
			if e.Owed {
				owed++
			}
		}
	}
	taken := len(ls) == 0 || g.appendOwed(ls, owed)
	changed := false
	for _, name := range names {
		switch e := c[name]; {
		case taken || e.Count == 0:
			delete(c, name)
			changed = true
		case !e.Owed:
			e.Owed = true
			changed = true
		}
	}
	return changed
}

// writeCounts rewrites f, the Counts file under its lock, with c: one write from its start, then
// cut to its length, never emptied first, so a read without the lock finds the old value, the
// new one, or for a moment one that does not parse. A write that fails (a disk full) loses what
// changed since the file's last write, so it counts a line not taken (Unwritten), which the
// server's checks warn of.
func (g Log) writeCounts(f *os.File, c counts) {
	b, err := json.Marshal(c)
	if err == nil {
		b = append(b, '\n')
		if _, err = f.WriteAt(b, 0); err == nil {
			err = f.Truncate(int64(len(b)))
		}
	}
	if err != nil {
		g.unwritten(1)
	}
}

// PendingLines are the counts in the Counts file at path not yet written, each as the line it
// will be (its key's fields, Count, Hour, Last), with whether its hour is the running one: read
// with no lock and writing nothing, so a read never waits on a writer and never changes the log.
// A read that does not parse is tried once more, then taken for an empty file.
func PendingLines(path string) []Pending { return pendingLines(path, time.Now()) }

// pendingLines is PendingLines at now.
func pendingLines(path string, now time.Time) []Pending {
	var c counts
	for try := 0; try < 2; try++ {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		c = counts{}
		if len(b) == 0 || json.Unmarshal(b, &c) == nil {
			break
		}
		c = nil
	}
	hour := now.UTC().Format(HourFormat)
	var names []string
	for name, e := range c {
		if e != nil && e.Count > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var ps []Pending
	for _, name := range names {
		l := c[name].countLine()
		l.T = l.Last
		state := PendingDue
		if c[name].Hour == hour {
			state = PendingSoFar
		}
		ps = append(ps, Pending{State: state, Line: l})
	}
	return ps
}

// Pending is a count not yet written (PendingLines): the line it will be, and its State.
type Pending struct {
	State string
	Line  Line
}

// A pending count's state: its hour still running, so far; past, due at the counter's next call.
const (
	PendingSoFar = "so-far"
	PendingDue   = "due"
)

// pendingLine is what the reader prints for a pending count: the line it will be, and its state.
type pendingLine struct {
	Pending *Line  `json:"pending"`
	State   string `json:"state"`
}

// PendingLine is what the reader prints for a pending count p, with its words.
func PendingLine(p Pending) string {
	l := p.Line
	if k, ok := KindOf(l.Kind); ok {
		l.Msg = k.Words(l) + countWords(l)
	}
	b, _ := json.Marshal(pendingLine{Pending: &l, State: p.State})
	return string(b)
}
