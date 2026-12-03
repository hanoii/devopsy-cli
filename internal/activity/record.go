package activity

import (
	"bufio"
	"encoding/json"
	"errors"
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
	return RecordPrefix + kind + "." + strconv.Itoa(pid)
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
	var l Line
	found := false
	r := bufio.NewReader(f)
	for {
		raw, err := readLine(r)
		if err != nil {
			break
		}
		// A line cut by a kill reads as no JSON: the one before it stands.
		var each Line
		if json.Unmarshal([]byte(raw), &each) == nil && each.Kind != "" {
			l, found = each, true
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
func (g Log) End(path string, now time.Time, set func(*Line)) bool {
	taken, ok := Take(path)
	if !ok {
		return false
	}
	defer os.Remove(taken)
	start, ok := ReadRecord(taken)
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

// Locked says whether something holds the lock on the file at path, judged by a lock of its own
// taken without waiting (how: syscall.LOCK_SH or LOCK_EX): false for no file. A lock it got is
// held on the file it returns, for its caller to close.
func Locked(path string, how int) (locked bool, f *os.File) {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return false, nil
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		return errors.Is(err, syscall.EWOULDBLOCK), nil
	}
	return false, f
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

// processGone says whether no process pid runs, a zombie counted as gone (where /proc tells).
func processGone(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows the command's closing parenthesis.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && i+2 < len(s) && s[i+2] == 'Z'
}

// Leftover says whether the file at path, a record's name around it (r.New or r.Taken), is left
// by a process gone: a start that never renamed its record (its lock free and its maker gone) or
// a taker that never ended it (its taker gone). A leftover is removed with no line: its end was
// never written, or was, and the view says "no end written" for the first.
func Leftover(path string, r RecordFile) bool {
	switch {
	case r.Taken:
		return processGone(r.Pid)
	case r.New:
		locked, f := Locked(path, syscall.LOCK_EX)
		if f != nil {
			f.Close()
		}
		return !locked && processGone(r.Pid)
	}
	return false
}
