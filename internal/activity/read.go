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

// OpenLine is what the reader prints for an open record in state, its start's fields l, with
// its start's words (a record holds no msg): shown alone where its start was not read.
func OpenLine(state string, l Line) string {
	if k, ok := KindOf(l.Kind); ok && l.Msg == "" {
		l.Msg = k.Words(l)
	}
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

// ReadOn reads the live log at path past pos (where a read ended, Read.Live): its whole lines,
// a line still being written left for the next read, and where it ended. A rotation since pos
// (the path another file) has the file read found as path.1 by its inode and read past pos to
// its end, its last line kept, then the new file from its start; a file cut shorter than pos is
// read from its start. The log missing, or new and not yet the reader's (a rotation's moments,
// rotationGap, the writer's too), reads nothing, pos kept; an error only where it cannot be
// opened otherwise.
func ReadOn(path string, pos Position) ([]Entry, Position, error) {
	f, err := openRegular(path, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) || rotationGap(path, err) {
		return nil, pos, nil
	}
	if err != nil {
		return nil, pos, err
	}
	defer f.Close()
	var es []Entry
	switch fi, serr := f.Stat(); {
	case inoOf(f) != pos.Ino:
		if pos.Ino != 0 {
			es = readOld(path+".1", pos)
		}
		pos = Position{Ino: inoOf(f)}
	case serr == nil && fi.Size() < pos.Offset:
		pos.Offset = 0
	}
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return es, pos, err
	}
	more, n, err := readLines(f, time.Time{}, false)
	pos.Offset += n
	return append(es, more...), pos, err
}

// readOld is the lines of old past pos, to its end, its last line kept, where it is the file pos
// was read in (its inode): none else.
func readOld(old string, pos Position) []Entry {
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
	es, _, _ := readLines(f, time.Time{}, true)
	return es
}

// Follow calls fn with each whole line written to the live log at path past pos, polling it
// every each (ReadOn), until ctx ends. An error only where the log cannot be opened.
func Follow(ctx context.Context, path string, pos Position, each time.Duration, fn func(Entry)) error {
	tick := time.NewTicker(each)
	defer tick.Stop()
	for {
		es, next, err := ReadOn(path, pos)
		if err != nil {
			return err
		}
		for _, e := range es {
			fn(e)
		}
		pos = next
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
