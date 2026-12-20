package activity

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Log is where lines go: the log's path (Path on a server) and the file that counts the lines
// it did not take (beside the deploy user's server.yaml), "" for none. A release build passes
// Path, never a path from a variable.
type Log struct {
	Path, Unwritten string
	// Counts is the counter's file (AppendCounted), beside Unwritten, "" for none: every counted
	// line is then written in full.
	Counts string
	// Max is a line's cap, its newline included: MaxLine when 0, MaxDoorLine for the door's
	// lines, which always encode at it.
	Max int
	// Ask, a project user's, hands each line encoded to the door to write (--door activity), in
	// Path's place and never with it: its error ErrNoLog where the server has no door or writes
	// no log.
	Ask func(line []byte) error
	// test is a test's hooks into DoorTurn, nil for none.
	test *turnHooks
}

// turnHooks are a test's: DoorTurn's clock, where it ends a turn as a kill would, and whether it
// skips its sync, which only a crash of the machine would tell (macOS's is a full flush, which a
// test of many turns would spend its time in).
type turnHooks struct {
	clock  func() time.Time
	endAt  func(step string) bool
	noSync bool
}

// reopenWait is how long an open of the log waits out a rotation (openPast).
const reopenWait = 100 * time.Millisecond

// Append writes l as one line (Encode) to the log, and never fails, delays nor speaks in what
// it records: a line the log does not take adds a byte to the Unwritten file, and a line it
// takes removes it, so the file means the log takes no lines now. Each line is one write of a
// regular file opened to append without waiting (openRegular) and never made (the directory
// is root's), synced: lines of writers at once never interleave, and the last ones before a
// crash are kept. A server never set up has no Log (Path "").
//
// Several lines (a counter's flush) are one write and one sync, each line encoded alone: a line
// that does not encode is counted unwritten, the others written. Whether the log took them (a
// line that does not encode never will, and is no reason to try again).
func (g Log) Append(ls ...Line) bool { return g.appendOwed(ls, 0) }

// ErrNoLog is an ask's error (Log.Ask) where the server has no door or writes no log.
var ErrNoLog = errors.New("this server writes no activity log for this user")

// On says whether g writes lines: to the log's file (Path) or through the door (Ask).
func (g Log) On() bool { return g.Path != "" || g.Ask != nil }

// Asked hands l, encoded at MaxLine, to g's door (Ask), its error the ask's, or Encode's for a
// line that does not encode; ErrNoLog for a g that asks nothing.
func (g Log) Asked(l Line) error {
	if g.Ask == nil {
		return ErrNoLog
	}
	line, err := Encode(l, time.Now(), MaxLine)
	if err != nil {
		return err
	}
	return g.Ask(line)
}

// appendOwed is Append, the first owed of ls lines counted unwritten already (a counter's owed
// counts, flushPast): a line not taken counts once, however often it is tried again.
func (g Log) appendOwed(ls []Line, owed int) bool {
	if g.Ask != nil {
		// Each asked alone: the door takes one line an ask, and counts nothing it owes.
		taken := len(ls) > 0
		for _, l := range ls {
			taken = g.Asked(l) == nil && taken
		}
		return taken
	}
	if g.Path == "" || len(ls) == 0 {
		return false
	}
	var b []byte
	n := 0
	now := time.Now()
	for i, l := range ls {
		line, err := Encode(l, now, cmp.Or(g.Max, MaxLine))
		switch {
		case err != nil && i >= owed:
			g.unwritten(1)
		case err == nil:
			b = append(b, line...)
			if i >= owed {
				n++
			}
		}
	}
	if len(b) == 0 {
		return true
	}
	f, err := openPast(g.Path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		g.unwritten(n)
		return false
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		g.unwritten(n)
		return false
	}
	if g.Unwritten != "" {
		_ = os.Remove(g.Unwritten)
	}
	return true
}

// openPast opens the log at path with flag (openLog), its writer's or a reader's, waiting out
// up to reopenWait the two states a rotation shows for a moment (rotationGap).
func openPast(path string, flag int) (*os.File, error) {
	f, gap, err := openLog(path, flag)
	for deadline := time.Now().Add(reopenWait); gap && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		f, gap, err = openLog(path, flag)
	}
	return f, err
}

// openLog opens the log at path with flag (openRegular), its writer's or a reader's, and says
// whether an open that failed met a rotation (gap, rotationGap), judged with a look at the
// path taken before the open.
func openLog(path string, flag int) (f *os.File, gap bool, err error) {
	before, _ := os.Lstat(path)
	f, err = openRegular(path, flag)
	return f, rotationGap(path, before, err), err
}

// rotationGap says whether err, an open's of the log at path, by its writer or a reader, is one
// of the two states a rotation shows for a moment: the log gone from a directory that is
// (logrotate's rename before its create), or a new log not yet the caller's to open (its
// create, which makes it root's, before it gives it to its owner). A new log is one empty
// after the open, or one that at the look before it (before, nil for nothing there) was
// empty, not there or another file: given to its owner and written between the open and the
// look after it, a new log holds lines by then, as a log never the caller's does, and only
// that one is the same file with lines on both sides of the open.
func rotationGap(path string, before os.FileInfo, err error) bool {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return exists(filepath.Dir(path))
	case errors.Is(err, fs.ErrPermission):
		after, serr := os.Lstat(path)
		if serr != nil || !after.Mode().IsRegular() {
			return false
		}
		return after.Size() == 0 || before == nil || before.Size() == 0 || !os.SameFile(before, after)
	}
	return false
}

// exists says whether something is at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Unwrote counts n lines the log did not take, Unwritten's (W0016): a line its writer could not
// even try (the door's turn, its lock's file or its state failing).
func (g Log) Unwrote(n int) { g.unwritten(n) }

// unwritten counts n lines the log did not take.
func (g Log) unwritten(n int) {
	if g.Unwritten == "" {
		return
	}
	f, err := os.OpenFile(g.Unwritten, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(bytes.Repeat([]byte{'x'}, n))
	_ = f.Close()
}

// UnwrittenCount is how many lines the log did not take since it last took one: the
// Unwritten file's size, 0 without it.
func UnwrittenCount(file string) int64 {
	fi, err := os.Stat(file)
	if err != nil {
		return 0
	}
	return fi.Size()
}
