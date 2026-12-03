package activity

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Entry is one line as read: its bytes as the file holds them, and the line they parse to
// (Parsed false for one that does not, shown by its bytes). Open is an open record's state,
// OpenRunning or OpenCut, for an entry that is no line of the log but an operation's record
// as the reader prints it after the log's lines (OpenLine), its start's fields in Line.
type Entry struct {
	Raw    string
	Line   Line
	Parsed bool
	Open   string
}

// An open record's state as the reader finds it: its lock held, its operation runs; free, the
// operation ended with no end, which the next lock-taker's sweep writes as cut.
const (
	OpenRunning = "running"
	OpenCut     = "cut"
)

// openLine is what the reader prints for an open record: its start's fields and its state.
type openLine struct {
	Open  *Line  `json:"open"`
	State string `json:"state"`
}

// OpenLine is what the reader prints for an open record in state, its start's fields l.
func OpenLine(state string, l Line) string {
	b, _ := json.Marshal(openLine{Open: &l, State: state})
	return string(b)
}

// Read is what ReadSince found: the lines in the files' order, oldest first, and the rotated
// files it could not read (another version's, or one the reader may not open); Live where the
// live log's read ended, for Follow.
type Read struct {
	Entries []Entry
	Unread  []string
	Live    Position
}

// Position is where a read of the log stopped: its file (by inode) and the bytes read.
type Position struct {
	Ino    uint64
	Offset int64
}

// maxRead caps a line as read: longer is no line of devopsy's, kept to its first bytes, the
// rest dropped.
const maxRead = 64 << 10

// ReadSince reads the log at path and its rotated files (path.N, path.N.gz, the highest
// oldest) for the lines since since: a rotated file last written before it is not opened.
// The log missing is an error (no log on this server); a rotated file that cannot be read is
// listed in Unread.
func ReadSince(path string, since time.Time) (Read, error) {
	var r Read
	rotated, err := rotatedFiles(path)
	if err != nil {
		return r, err
	}
	for _, f := range rotated {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().Before(since) {
			continue
		}
		if err := r.readFile(f, since); err != nil {
			r.Unread = append(r.Unread, f)
		}
	}
	if err := r.readLive(path, since); err != nil {
		return r, err
	}
	return r, nil
}

// readLive reads the live log as readFile does, and where it stopped.
func (r *Read) readLive(path string, since time.Time) error {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	es, n, err := readLines(f, since)
	if err != nil {
		return err
	}
	r.Entries = append(r.Entries, es...)
	r.Live = Position{Ino: inoOf(f), Offset: n}
	return nil
}

// inoOf is f's inode, 0 where it cannot tell.
func inoOf(f *os.File) uint64 {
	if fi, err := f.Stat(); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return uint64(st.Ino)
		}
	}
	return 0
}

// rotatedFiles are path's rotated files, the oldest (the highest number) first.
func rotatedFiles(path string) ([]string, error) {
	names, err := filepath.Glob(path + ".*")
	if err != nil {
		return nil, err
	}
	type rotated struct {
		name string
		n    int
	}
	var rs []rotated
	for _, name := range names {
		num := strings.TrimSuffix(strings.TrimPrefix(name, path+"."), ".gz")
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 {
			continue
		}
		rs = append(rs, rotated{name, n})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].n > rs[j].n })
	out := make([]string, len(rs))
	for i, x := range rs {
		out[i] = x.name
	}
	return out, nil
}

// readFile adds the lines of file since since, a .gz one decompressed. Only a regular file is
// read, opened without waiting: a pipe at its path would hold the reader.
func (r *Read) readFile(file string, since time.Time) error {
	f, err := openRegular(file, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	var in io.Reader = f
	if strings.HasSuffix(file, ".gz") {
		z, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer z.Close()
		in = z
	}
	entries, _, err := readLines(in, since)
	if err != nil {
		return err
	}
	r.Entries = append(r.Entries, entries...)
	return nil
}

// readLines are in's lines since since, a line with no newline yet (being written) left for
// the next read, and the bytes of the whole lines read.
func readLines(in io.Reader, since time.Time) ([]Entry, int64, error) {
	br := bufio.NewReader(in)
	var entries []Entry
	var n int64
	for {
		raw, err := br.ReadString('\n')
		if err == io.EOF {
			return entries, n, nil
		}
		if err != nil {
			return nil, n, err
		}
		n += int64(len(raw))
		raw = strings.TrimSuffix(raw, "\n")
		if len(raw) > maxRead {
			raw = raw[:maxRead]
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		e := Parse(raw)
		if t, ok := e.Line.When(); e.Parsed && ok && t.Before(since) {
			continue
		}
		entries = append(entries, e)
	}
}

// readLine reads br's next line, its first maxRead bytes kept: io.EOF once there is none.
func readLine(br *bufio.Reader) (string, error) {
	var b []byte
	for {
		chunk, more, err := br.ReadLine()
		if err != nil {
			return "", err
		}
		b = append(b, chunk[:min(len(chunk), maxRead-len(b))]...)
		if !more {
			return string(b), nil
		}
	}
}

// errNotRegular is openRegular's for what is no regular file.
var errNotRegular = errors.New("not a regular file")

// openRegular opens path with flag, never waiting on what is at it (O_NONBLOCK: a pipe nobody
// reads or writes), never through a link at it (O_NOFOLLOW: the setup refuses one, and lines
// must not land in whatever file it names), and only if it is a regular file.
func openRegular(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: errNotRegular}
	}
	return f, nil
}

// Parse is raw, one line of the log as read, or an open record as the reader prints it
// (OpenLine).
func Parse(raw string) Entry {
	e := Entry{Raw: raw}
	var o openLine
	if json.Unmarshal([]byte(raw), &o) == nil && o.Open != nil && (o.State == OpenRunning || o.State == OpenCut) {
		e.Line, e.Parsed, e.Open = *o.Open, true, o.State
		return e
	}
	e.Parsed = json.Unmarshal([]byte(raw), &e.Line) == nil
	return e
}

// Follow calls fn with each whole line written to the live log at path past pos (where a read
// ended, Read.Live), polling it every each, until ctx ends: a line still being written waits
// for its newline; a rotation (the path another file than the one read) is read to its end,
// then the new file from its start, as is a file cut shorter than what was read. An error
// only where the log cannot be opened at all.
func Follow(ctx context.Context, path string, pos Position, each time.Duration, fn func(Entry)) error {
	f, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { f.Close() }()
	if inoOf(f) != pos.Ino {
		pos.Offset = 0
	}
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return err
	}
	read := pos.Offset
	pending := ""
	tick := time.NewTicker(each)
	defer tick.Stop()
	for {
		// What was written since, whole lines only.
		br := bufio.NewReader(f)
		for {
			raw, err := br.ReadString('\n')
			read += int64(len(raw))
			if err != nil {
				pending += raw
				break
			}
			raw = strings.TrimSuffix(pending+raw, "\n")
			pending = ""
			if len(raw) > maxRead {
				raw = raw[:maxRead]
			}
			if strings.TrimSpace(raw) != "" {
				fn(Parse(raw))
			}
		}
		// Read to its end: a rotation or a cut makes the path's file the one to read next.
		if next, err := openRegular(path, os.O_RDONLY); err == nil {
			fi, serr := next.Stat()
			switch {
			case inoOf(next) != inoOf(f):
				f.Close()
				f, read, pending = next, 0, ""
				continue
			case serr == nil && fi.Size() < read:
				next.Close()
				if _, err := f.Seek(0, io.SeekStart); err == nil {
					read, pending = 0, ""
				}
			default:
				next.Close()
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
