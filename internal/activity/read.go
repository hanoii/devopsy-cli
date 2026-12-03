package activity

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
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
	es, n, err := readLines(f, since, false)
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

// readFile adds the lines of file since since, a .gz one decompressed, its last line kept with
// no newline (a rotated file is written no more). Only a regular file is read, opened without
// waiting: a pipe at its path would hold the reader.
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
	entries, _, err := readLines(in, since, true)
	if err != nil {
		return err
	}
	r.Entries = append(r.Entries, entries...)
	return nil
}

// readLines are in's lines since since, and the bytes of the whole lines read: a last line with
// no newline is kept with last, else left for the next read (being written).
func readLines(in io.Reader, since time.Time, last bool) ([]Entry, int64, error) {
	lr := newLineReader(in)
	var entries []Entry
	var n int64
	add := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		e := Parse(raw)
		if t, ok := e.Line.When(); e.Parsed && ok && t.Before(since) {
			return
		}
		entries = append(entries, e)
	}
	for {
		raw, read, whole, err := lr.next()
		if err != nil {
			return nil, n, err
		}
		if !whole {
			if last {
				add(lr.rest())
			}
			return entries, n, nil
		}
		n += read
		add(raw)
	}
}

// lineReader reads lines kept to their first maxRead bytes: the rest of a longer one is read and
// dropped, never held, so a line no writer of devopsy's wrote costs only those bytes. A line
// with no newline yet is kept, so far, for the next call.
type lineReader struct {
	br   *bufio.Reader
	part []byte
}

func newLineReader(in io.Reader) *lineReader { return &lineReader{br: bufio.NewReader(in)} }

// next is the next line, without its newline, and the bytes read for it; whole false where the
// input ends before its newline, its start kept for the next call (rest). err is the input's,
// never io.EOF.
func (lr *lineReader) next() (line string, n int64, whole bool, err error) {
	for {
		chunk, err := lr.br.ReadSlice('\n')
		n += int64(len(chunk))
		chunk = bytes.TrimSuffix(chunk, []byte{'\n'})
		if room := maxRead - len(lr.part); room > 0 {
			lr.part = append(lr.part, chunk[:min(len(chunk), room)]...)
		}
		switch err {
		case nil:
			line = string(lr.part)
			lr.part = lr.part[:0]
			return line, n, true, nil
		case bufio.ErrBufferFull:
		case io.EOF:
			return "", n, false, nil
		default:
			return "", n, false, err
		}
	}
}

// rest is the line read so far with no newline, which it drops.
func (lr *lineReader) rest() string {
	s := string(lr.part)
	lr.part = lr.part[:0]
	return s
}

// reset starts lr over on in, what it held dropped.
func (lr *lineReader) reset(in io.Reader) {
	lr.br.Reset(in)
	lr.part = lr.part[:0]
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
// for its newline; a rotation (the path another file than the one read) has the old file read
// to its end, then the new file from its start, as is a file cut shorter than what was read;
// one since the read has the file read found as path.1 by its inode, past where the read
// stopped. The log missing waits for it (a rotation between its rename and its new file); an
// error only where it cannot be opened at all.
func Follow(ctx context.Context, path string, pos Position, each time.Duration, fn func(Entry)) error {
	tick := time.NewTicker(each)
	defer tick.Stop()
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
			return true
		}
	}
	var f *os.File
	for {
		var err error
		if f, err = openRegular(path, os.O_RDONLY); err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !wait() {
			return nil
		}
	}
	defer func() { f.Close() }()
	emit := func(raw string) {
		if strings.TrimSpace(raw) != "" {
			fn(Parse(raw))
		}
	}
	// drain passes on lr's whole lines to the end of what is there: the bytes read.
	drain := func(lr *lineReader) int64 {
		var n int64
		for {
			raw, read, whole, err := lr.next()
			n += read
			if err != nil || !whole {
				return n
			}
			emit(raw)
		}
	}
	// whole reads lr's file to its end, its last line kept: a file the log is no more.
	whole := func(lr *lineReader) {
		drain(lr)
		emit(lr.rest())
	}
	if inoOf(f) != pos.Ino {
		if old, err := openRegular(path+".1", os.O_RDONLY); err == nil {
			if pos.Ino != 0 && inoOf(old) == pos.Ino {
				if _, err := old.Seek(pos.Offset, io.SeekStart); err == nil {
					whole(newLineReader(old))
				}
			}
			old.Close()
		}
		pos.Offset = 0
	}
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return err
	}
	lr := newLineReader(f)
	read := pos.Offset
	for {
		read += drain(lr)
		if next, err := openRegular(path, os.O_RDONLY); err == nil {
			fi, serr := next.Stat()
			switch {
			case inoOf(next) != inoOf(f):
				// The old file once more to its end: a writer may have opened it before the rename.
				whole(lr)
				f.Close()
				f, read = next, 0
				lr.reset(f)
				continue
			case serr == nil && fi.Size() < read:
				next.Close()
				if _, err := f.Seek(0, io.SeekStart); err == nil {
					read = 0
					lr.reset(f)
				}
			default:
				next.Close()
			}
		}
		if !wait() {
			return nil
		}
	}
}
