package activity

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// An open record is an operation's file while it runs (internals/activity.md): its start's
// fields as JSON lines, the last whole one the record's, in the environment's directory, named
// RecordPrefix<kind>.<pid>. The operation holds a lock on it for its life, taken under its
// NewSuffix name before the name exists (the start renames it), so a record without its lock
// is one whose operation ended. Whoever ends it takes it first, by a rename to
// <record>TakenInfix<the taker's pid>: one rename wins, so an end is written at most once.
const (
	RecordPrefix = ".devopsy-activity."
	NewSuffix    = ".new"
	TakenInfix   = ".taken."
)

// RecordName is the record's name for an operation of kind run by pid.
func RecordName(kind string, pid int) string {
	return RecordPrefix + RecordID(kind, pid)
}

// RecordID is the record's name for an operation of kind run by pid without its prefix,
// <kind>.<pid>: what names one process's operation in what it leaves elsewhere (a stop line's
// stopper), even where a data hook's operation shares its sync's op.
func RecordID(kind string, pid int) string {
	return kind + "." + strconv.Itoa(pid)
}

// RecordFile is a file in an environment's directory whose name is a record's, or one of the
// two names around it: a record not yet started (New), or taken by a taker that never ended it
// (Taken), Pid then its maker's or its taker's.
type RecordFile struct {
	Kind  string
	Pid   int
	New   bool
	Taken bool
}

// ParseRecordName reads a name in an environment's directory as a record's, false for any
// other.
func ParseRecordName(name string) (RecordFile, bool) {
	rest, ok := strings.CutPrefix(name, RecordPrefix)
	if !ok {
		return RecordFile{}, false
	}
	var r RecordFile
	if base, taker, found := strings.Cut(rest, TakenInfix); found {
		pid, err := strconv.Atoi(taker)
		if err != nil || pid <= 0 {
			return RecordFile{}, false
		}
		r.Taken, r.Pid, rest = true, pid, base
	}
	rest, r.New = strings.CutSuffix(rest, NewSuffix)
	i := strings.LastIndexByte(rest, '.')
	if i < 0 {
		return RecordFile{}, false
	}
	pid, err := strconv.Atoi(rest[i+1:])
	if err != nil || pid <= 0 || (r.Taken && r.New) {
		return RecordFile{}, false
	}
	if !r.Taken {
		r.Pid = pid
	}
	if _, known := KindOf(rest[:i]); !known {
		return RecordFile{}, false
	}
	r.Kind = rest[:i]
	return r, true
}

// WriteRecord appends l to the record at path as one JSON line, in place: the file is opened to
// append and never made, so a record taken meanwhile is never made again, and it stays the file
// its operation's lock is on.
func WriteRecord(path string, l Line) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	f, err := openRegular(path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ReadRecord is the record at path: its last line that parses, false for a record with none (one
// whose operation was killed before its start filled it, or no record).
func ReadRecord(path string) (Line, bool) {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return Line{}, false
	}
	defer f.Close()
	return readRecord(f)
}

// OpenRecord reads the record listed at path and says whether its operation still runs (its
// lock held: OpenRunning) or was cut (OpenCut), both through one open file, which a taker's
// rename does not move. A record taken since it was listed is read under its taken name; with
// neither name there, its taker removed the taken one once its end was written, and it is no
// longer open (false).
func OpenRecord(path string) (start Line, state string, ok bool) {
	f, err := openRegular(path, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		taken, _ := filepath.Glob(globQuote(path) + TakenInfix + "*")
		if len(taken) == 0 {
			return Line{}, "", false
		}
		f, err = openRegular(taken[0], os.O_RDONLY)
	}
	if err != nil {
		return Line{}, "", false
	}
	defer f.Close()
	if start, ok = readRecord(f); !ok {
		return Line{}, "", false
	}
	// Shared, and let go with the file: a reader never holds off a sweep's test (Locked).
	if held, _ := lockTest(f, syscall.LOCK_SH, 0); held {
		return start, OpenRunning, true
	}
	return start, OpenCut, true
}

// globQuote is path with filepath.Match's special characters escaped.
func globQuote(path string) string {
	var b strings.Builder
	for _, r := range path {
		if strings.ContainsRune(`*?[\`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// readRecord is ReadRecord's, from in.
func readRecord(in io.Reader) (Line, bool) {
	var l Line
	found := false
	lr := newLineReader(in)
	for {
		raw, _, whole, err := lr.next()
		if err != nil {
			break
		}
		if !whole {
			raw = lr.rest()
		}
		// A line cut by a kill reads as no JSON: the one before it stands.
		var each Line
		if json.Unmarshal([]byte(raw), &each) == nil && each.Kind != "" {
			l, found = each, true
		}
		if !whole {
			break
		}
	}
	return l, found
}

// Take takes the record at path by its rename to the taker's name (TakenInfix, this process's
// pid): false where another took it first, or there is none. The record's fields follow, the
// taken file to remove once its end is written (EndTaken).
func Take(path string) (taken string, ok bool) {
	taken = path + TakenInfix + strconv.Itoa(os.Getpid())
	if os.Rename(path, taken) != nil {
		return "", false
	}
	return taken, true
}

// End takes the record at path (Take) and writes its end from the record's fields: its result,
// and whatever set changes (a step, an exit, where a cut was, no time), its took from the
// record's start. Nothing for a record another took first; a record with no fields is removed
// with no line. True when it took the record, whatever the log did with the line.
//
// The record is opened before it is taken and read through that: a sweep may remove what it
// takes for a leftover (its lock free) as soon as it is taken.
func (g Log) End(path string, now time.Time, set func(*Line)) bool {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer f.Close()
	taken, ok := Take(path)
	if !ok {
		return false
	}
	defer os.Remove(taken)
	start, ok := readRecord(f)
	if !ok {
		return true
	}
	end := start
	end.T, end.Phase, end.Msg, end.V = "", PhaseEnd, "", ""
	if began, ok := start.When(); ok {
		ms := now.Sub(began).Milliseconds()
		end.Took = &ms
	}
	if set != nil {
		set(&end)
	}
	g.Append(end)
	return true
}

// readerHold is how long Locked tries a lock a reader may hold: OpenRecord's test holds it for
// a moment, an operation's script for its life.
const readerHold = 250 * time.Millisecond

// Locked says whether an operation holds the lock on the file at path, judged by an exclusive
// lock of its own, tried again for up to readerHold while held (a reader's test, OpenRecord's,
// holds it shared for a moment, and a flock cannot tell it from the script's): false for no
// file. A lock it got is held on the file it returns, for its caller to close.
func Locked(path string) (locked bool, f *os.File) {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return false, nil
	}
	held, err := lockTest(f, syscall.LOCK_EX, readerHold)
	if held || err != nil {
		f.Close()
		return held, nil
	}
	return false, f
}

// lockTest is the one test of an operation's lock on f, the record's or a name around it: a lock
// of how (flock's LOCK_SH or LOCK_EX), tried again for up to hold while another holds one. held
// when another still does; else the lock is f's, until f is closed, or err where flock failed
// otherwise.
func lockTest(f *os.File, how int, hold time.Duration) (held bool, err error) {
	for deadline := time.Now().Add(hold); ; time.Sleep(5 * time.Millisecond) {
		err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return false, err
		}
		if !time.Now().Before(deadline) {
			return true, nil
		}
	}
}

// Records are the records in dir by name, their names' parts (ParseRecordName): none for a dir
// that is not there.
func Records(dir string) map[string]RecordFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	rs := map[string]RecordFile{}
	for _, e := range entries {
		if r, ok := ParseRecordName(e.Name()); ok && e.Type().IsRegular() {
			rs[filepath.Join(dir, e.Name())] = r
		}
	}
	return rs
}

// Leftover says whether the file at path, a record's name around it (r.New or r.Taken), is left
// over: its lock free, the script that made it is gone (the record's lock is its for its life,
// under both names). A new name is judged only once older than NewAge, its age read before its
// lock is tested: a record made outside the environment's release lock (a holder's, before its
// lock wait) may be between its name and its lock, and the test's own lock would make its
// maker's fail. A leftover is removed with no line: a start never written, or an end its taker
// wrote or never will, which the view then says.
func Leftover(path string, r RecordFile) bool {
	if !r.New && !r.Taken {
		return false
	}
	if r.New {
		fi, err := os.Lstat(path)
		if err != nil || time.Since(fi.ModTime()) < NewAge {
			return false
		}
	}
	locked, f := Locked(path)
	if f != nil {
		f.Close()
	}
	return !locked && f != nil
}

// NewAge is how old a record's new name is before a sweep judges it: its maker locks it within
// moments.
const NewAge = time.Minute
