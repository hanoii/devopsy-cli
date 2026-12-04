package activity

import (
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
}

// reopenWait is how long a write waits out a rotation (rotating).
const reopenWait = 100 * time.Millisecond

// Append writes l as one line (Encode) to the log, and never fails, delays nor speaks in what
// it records: a line the log does not take adds a byte to the Unwritten file, and a line it
// takes removes it, so the file means the log takes no lines now. Each line is one write of a
// regular file opened to append without waiting (openRegular) and never made (the directory
// is root's), synced: lines of writers at once never interleave, and the last ones before a
// crash are kept. A server never set up has no Log (Path "").
func (g Log) Append(l Line) {
	if g.Path == "" {
		return
	}
	b, err := Encode(l, time.Now(), MaxLine)
	if err != nil {
		g.unwritten()
		return
	}
	f, err := openRegular(g.Path, os.O_WRONLY|os.O_APPEND)
	for deadline := time.Now().Add(reopenWait); g.rotating(err) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		f, err = openRegular(g.Path, os.O_WRONLY|os.O_APPEND)
	}
	if err != nil {
		g.unwritten()
		return
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		g.unwritten()
		return
	}
	if g.Unwritten != "" {
		_ = os.Remove(g.Unwritten)
	}
}

// rotating says whether err, the log's open's, is one of the two states a rotation shows for
// a moment (rotationGap).
func (g Log) rotating(err error) bool { return rotationGap(g.Path, err) }

// rotationGap says whether err, an open's of the log at path, by its writer or a reader, is one
// of the two states a rotation shows for a moment: the log gone from a directory that is
// (logrotate's rename before its create), or a new log, empty, not yet the caller's to open
// (its create, which makes it root's, before it gives it to its owner).
func rotationGap(path string, err error) bool {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return exists(filepath.Dir(path))
	case errors.Is(err, fs.ErrPermission):
		fi, serr := os.Lstat(path)
		return serr == nil && fi.Mode().IsRegular() && fi.Size() == 0
	}
	return false
}

// exists says whether something is at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// unwritten counts a line the log did not take.
func (g Log) unwritten() {
	if g.Unwritten == "" {
		return
	}
	f, err := os.OpenFile(g.Unwritten, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write([]byte{'x'})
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
