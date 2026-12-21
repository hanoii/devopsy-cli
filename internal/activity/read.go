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
	// Pending is a pending count's state (PendingSoFar, PendingDue), for an entry that is no
	// line of the log but a count not yet written as the reader prints it (PendingLine).
	Pending string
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
	// A record's At is where its operation got so far (an import's first write), never printed:
	// at is an end's field alone (a cut's place, a destroy's made-again).
	l.At = ""
	if k, ok := KindOf(l.Kind); ok && l.Msg == "" {
		l.Msg = k.Words(l)
		if IsRemoval(l.Kind) {
			// A removal's record holds what went, never what was asked (RecordOf).
			l.Msg = openRemovalWords(l)
		}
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
	// Unlisted is the log's directory where it could not be listed: its rotated files unknown,
	// none of them read.
	Unlisted string
	Live     Position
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
// oldest) for the lines since since: a rotated file last written before it is not read.
// The log missing is an error (no log on this server); a rotated file that cannot be read is
// listed in Unread.
func ReadSince(path string, since time.Time) (Read, error) { return readSince(path, since, nil) }

// rereads bounds holdLog's tries: a rotation is rare, two during one read rarer still.
const rereads = 5

// readSince is ReadSince, moved called after each try's listing of the rotated files (a test's
// rotation): the files held (holdLog), then read.
func readSince(path string, since time.Time, moved func()) (Read, error) {
	var r Read
	h, err := holdLog(path, moved)
	if err != nil {
		return r, err
	}
	defer h.close()
	r.Unlisted = h.unlisted
	for _, f := range h.within(since) {
		if f.f == nil {
			r.Unread = append(r.Unread, f.name)
			continue
		}
		if err := r.readFile(f, since); err != nil {
			r.Unread = append(r.Unread, f.name)
		}
	}
	es, n, err := readLines(h.live, since, false)
	if err != nil {
		return r, err
	}
	r.Entries = append(r.Entries, es...)
	r.Live = Position{Ino: inoOf(h.live), Offset: n}
	return r, nil
}

// heldLog is the log's files as one read holds them: the live log, and its rotated files, the
// oldest first, each nil where it could not be opened.
type heldLog struct {
	live    *os.File
	rotated []held
	// unlisted is the log's directory where it could not be listed: its rotated files unknown.
	unlisted string
}

// within are h's rotated files that may hold lines since since, the oldest first: each opened
// one last written since, and each that could not be opened (its f nil) unless it was last
// written before (a file no reader knows the age of reaching it). None where the log's directory
// could not be listed (unlisted), which its reader says as a gap of its own.
func (h heldLog) within(since time.Time) []held {
	var out []held
	for _, f := range h.rotated {
		var fi os.FileInfo
		var err error
		if f.f == nil {
			fi, err = os.Stat(f.name)
		} else {
			fi, err = f.f.Stat()
		}
		if err == nil && fi.ModTime().Before(since) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// close lets every file held go.
func (h heldLog) close() {
	h.live.Close()
	for _, f := range h.rotated {
		if f.f != nil {
			f.f.Close()
		}
	}
}

// holdLog holds the log at path and its rotated files for a read, moved called after each
// try's listing of the rotated files (a test's rotation). The live log is opened first
// (openPast, through a rotation's moments), then the rotated files, all held while read: a
// rotation meanwhile (once all are open, the live log's path another file or none, or the
// rotated files listed again not the ones held, which logrotate shifts and compresses before it
// renames the live log) has every file held again, as names have moved, so that each line is
// read once; past rereads tries, the last is held as it is.
func holdLog(path string, moved func()) (heldLog, error) {
	for try := 1; ; try++ {
		h, again, err := holdLogOnce(path, moved, try < rereads)
		if !again {
			return h, err
		}
	}
}

// holdLogOnce is one try of holdLog; again where a rotation moved the files during it and
// another try is left (more), nothing held then.
func holdLogOnce(path string, moved func(), more bool) (h heldLog, again bool, err error) {
	live, err := openPast(path, os.O_RDONLY)
	if err != nil {
		return h, false, err
	}
	// A directory that cannot be listed hides its rotated files: a gap, never none.
	rotated, err := rotatedFiles(path)
	if err != nil {
		h.unlisted = filepath.Dir(path)
	}
	if moved != nil {
		moved()
	}
	h.live = live
	for _, name := range rotated {
		f, _ := openRegular(name, os.O_RDONLY)
		h.rotated = append(h.rotated, held{name, f})
	}
	if fi, err := os.Lstat(path); more && (err != nil || !sameFile(fi, live) || h.unlisted == "" && rotatedMoved(path, h.rotated)) {
		h.close()
		return heldLog{}, true, nil
	}
	return h, false, nil
}

// held is a rotated file listed, f nil where it could not be opened.
type held struct {
	name string
	f    *os.File
}

// rotatedMoved says whether path's rotated files, listed again, are no longer hs: another
// listing, or a name another file now than the one opened, or gone since.
func rotatedMoved(path string, hs []held) bool {
	now, err := rotatedFiles(path)
	if err != nil || len(now) != len(hs) {
		return true
	}
	for i, h := range hs {
		fi, err := os.Lstat(h.name)
		if now[i] != h.name || err != nil || (h.f != nil && !sameFile(fi, h.f)) {
			return true
		}
	}
	return false
}

// sameFile says whether fi, a path's, is f's file, by its inode.
func sameFile(fi os.FileInfo, f *os.File) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Ino) == inoOf(f)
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

// rotatedFiles are path's rotated files, one per number, the oldest (the highest number)
// first: path.N over path.N.gz, which gzip writes beside it, cut short until it ends, path.N
// removed only then.
// The directory is listed with its error (os.ReadDir), never through a glob, which takes one
// it cannot list for one that holds no rotated file.
func rotatedFiles(path string) ([]string, error) {
	des, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	base := filepath.Base(path) + "."
	byNum := map[int]string{}
	for _, de := range des {
		rest, ok := strings.CutPrefix(de.Name(), base)
		if !ok {
			continue
		}
		name := path + "." + rest
		num, gz := strings.CutSuffix(rest, ".gz")
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 {
			continue
		}
		if _, ok := byNum[n]; !ok || !gz {
			byNum[n] = name
		}
	}
	nums := make([]int, 0, len(byNum))
	for n := range byNum {
		nums = append(nums, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(nums)))
	out := make([]string, len(nums))
	for i, n := range nums {
		out[i] = byNum[n]
	}
	return out, nil
}

// readFile adds the lines of f, a rotated file, since since (readRotated).
func (r *Read) readFile(f held, since time.Time) error {
	return readRotated(f, func(in io.Reader) error {
		entries, _, err := readLines(in, since, true)
		r.Entries = append(r.Entries, entries...)
		return err
	})
}

// readRotated reads f, a rotated file held, through read: a .gz one decompressed. Only a regular
// file is held, opened without waiting (openRegular): a pipe at its path would hold the reader.
func readRotated(f held, read func(io.Reader) error) error {
	var in io.Reader = f.f
	if strings.HasSuffix(f.name, ".gz") {
		z, err := gzip.NewReader(f.f)
		if err != nil {
			return err
		}
		defer z.Close()
		in = z
	}
	return read(in)
}

// readLines are in's lines since since, and the bytes of the whole lines read (eachLine).
func readLines(in io.Reader, since time.Time, last bool) ([]Entry, int64, error) {
	var entries []Entry
	n, err := eachLine(in, since, last, func(e Entry) { entries = append(entries, e) })
	if err != nil {
		return nil, n, err
	}
	return entries, n, nil
}

// eachLine calls add with each entry of in's lines since since, a last line with no newline
// kept with last, else left for the next read (being written). n is the bytes of the whole lines
// read.
func eachLine(in io.Reader, since time.Time, last bool, add func(Entry)) (n int64, err error) {
	lr := newLineReader(in)
	each := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		for _, e := range parseLogLine(raw) {
			if t, ok := e.Line.When(); e.Parsed && ok && t.Before(since) {
				continue
			}
			add(e)
		}
	}
	for {
		raw, read, whole, err := lr.next()
		if err != nil {
			return n, err
		}
		if !whole {
			if last {
				each(lr.rest())
			}
			return n, nil
		}
		n += read
		each(raw)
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
	var p pendingLine
	if json.Unmarshal([]byte(raw), &p) == nil && p.Pending != nil && (p.State == PendingSoFar || p.State == PendingDue) {
		e.Line, e.Parsed, e.Pending = *p.Pending, true, p.State
		return e
	}
	e.Parsed = json.Unmarshal([]byte(raw), &e.Line) == nil
	return e
}

// unparsedLine is what --json prints for a line of the log that does not parse (a line cut
// short, a line no writer of devopsy's wrote): its bytes as a string, invalid UTF-8 replaced.
type unparsedLine struct {
	Unparsed string `json:"unparsed"`
}

// UnparsedLine is raw, a line that does not parse, as --json prints it: an object of the
// reader's own, as an open record (OpenLine) and a pending count (PendingLine) are.
func UnparsedLine(raw string) string {
	b, _ := json.Marshal(unparsedLine{Unparsed: raw})
	return string(b)
}

// lineStart is how every line of the log starts: t is a line's first key, always set, a line
// holds no object within it, and no value holds these bytes, a quote in one being escaped.
const lineStart = `{"t":"`

// parseLogLine is raw, one line of the log as read, as its entries: one, unless it does not
// parse and a line that does starts within it (lineStart, its last), which is then read on its
// own, what stands before it shown as the cut line it is. A writer ended inside its one write
// (a KILL between two pages) leaves a line cut short with no newline, which the next line
// appended, anyone's, is joined to: read whole, that next line would parse for no reader.
func parseLogLine(raw string) []Entry {
	e := Parse(raw)
	if e.Parsed {
		return []Entry{e}
	}
	i := strings.LastIndex(raw, lineStart)
	if i <= 0 {
		return []Entry{e}
	}
	next := Parse(raw[i:])
	if !next.Parsed || next.Open != "" || next.Pending != "" {
		return []Entry{e}
	}
	return []Entry{{Raw: raw[:i]}, next}
}

// ReadOn reads the live log at path past pos (where a read ended, Read.Live): its whole lines,
// a line still being written left for the next read, and where it ended (tail.read, which says
// what a rotation since pos reads).
func ReadOn(path string, pos Position) ([]Entry, Position, error) {
	t := tail{path: path, pos: pos}
	defer t.close()
	es, err := t.read()
	return es, t.pos, err
}

// tail is a read of the live log at path past pos, the file read held in f across reads
// (Follow) once opened: a rotation moves it under any name, and it is still the file read.
type tail struct {
	path string
	f    *os.File
	pos  Position
}

// read is the whole lines past t.pos, a line still being written left for the next read. A
// rotation (the path another file) has the file read read to its end, its last line kept,
// then the new file from its start: the file held, else the one found as path.1 by its inode
// (a rotation before the first read); a file cut shorter than pos is read from its start. The
// log missing, or new and not yet the reader's (a rotation's moments, rotationGap, the
// writer's too), reads on in the file held, else nothing, pos kept; an error only where it
// cannot be opened otherwise.
func (t *tail) read() ([]Entry, error) {
	nf, gap, err := openLog(t.path, os.O_RDONLY)
	switch {
	case errors.Is(err, fs.ErrNotExist) || gap:
		nf = nil
	case err != nil:
		return nil, err
	}
	var es []Entry
	switch {
	case nf == nil:
	case inoOf(nf) != t.pos.Ino:
		switch {
		case t.f != nil:
			es = readRest(t.f, t.pos)
			t.close()
		case t.pos.Ino != 0:
			es = readOld(t.path+".1", t.pos)
		}
		t.f, t.pos = nf, Position{Ino: inoOf(nf)}
	case t.f == nil:
		t.f = nf
	default:
		nf.Close()
	}
	if t.f == nil {
		return es, nil
	}
	if fi, err := t.f.Stat(); err == nil && fi.Size() < t.pos.Offset {
		t.pos.Offset = 0
	}
	if _, err := t.f.Seek(t.pos.Offset, io.SeekStart); err != nil {
		return es, err
	}
	more, n, err := readLines(t.f, time.Time{}, false)
	t.pos.Offset += n
	return append(es, more...), err
}

// close lets the file held go.
func (t *tail) close() {
	if t.f != nil {
		t.f.Close()
		t.f = nil
	}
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
	return readRest(f, pos)
}

// readRest is the lines of f past pos, to its end, its last line kept: a file the log's
// rotation moved, written no more.
func readRest(f *os.File, pos Position) []Entry {
	if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
		return nil
	}
	es, _, _ := readLines(f, time.Time{}, true)
	return es
}

// Follow calls fn with each whole line written to the live log at path past pos, polling it
// every each (tail.read, the file read held across polls), until ctx ends. An error only where
// the log cannot be opened.
func Follow(ctx context.Context, path string, pos Position, each time.Duration, fn func(Entry)) error {
	t := tail{path: path, pos: pos}
	defer t.close()
	tick := time.NewTicker(each)
	defer tick.Stop()
	for {
		es, err := t.read()
		if err != nil {
			return err
		}
		for _, e := range es {
			fn(e)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// projectFiles are the projects' files under dir by their live file's path (ProjectFile): live
// those whose live file is there, alone those whose rotated file (.1) is there without it (a door
// ended right after its rotation's rename); none where it cannot be listed or dir is "".
func projectFiles(dir string) (live, alone []string) {
	if dir == "" {
		return nil, nil
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	names := map[string]bool{}
	for _, de := range des {
		names[de.Name()] = true
	}
	for _, de := range des {
		name := de.Name()
		switch stem, rotated := strings.CutSuffix(name, ".1"); {
		case strings.HasSuffix(name, ProjectSuffix):
			live = append(live, filepath.Join(dir, name))
		case rotated && strings.HasSuffix(stem, ProjectSuffix) && !names[stem]:
			alone = append(alone, filepath.Join(dir, stem))
		}
	}
	return live, alone
}

// ReadAll is ReadSince of the log at path, with every project's file under projects read too
// (ReadProjects), their lines merged by time (Merge), the files it could not read in Unread.
func ReadAll(path, projects string, since time.Time) (Read, error) {
	r, err := ReadSince(path, since)
	if err != nil {
		return r, err
	}
	p := ReadProjects(projects, since)
	r.Entries = Merge(append([][]Entry{r.Entries}, p.Lists...)...)
	r.Unread = append(r.Unread, p.Unread...)
	return r, nil
}

// Projects is what ReadProjects found: each project's lines in its file's order, and the files
// it could not read.
type Projects struct {
	Lists  [][]Entry
	Unread []string
}

// ReadProjects reads each project's file under dir, with its rotated one, since since, as
// ReadSince reads the log; nothing where dir is "" or not there (a server set up before it), and
// dir itself unread where it cannot be listed. A file removed meanwhile (the sweep) is none.
func ReadProjects(dir string, since time.Time) Projects {
	var p Projects
	if dir == "" {
		return p
	}
	if _, err := os.ReadDir(dir); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			p.Unread = append(p.Unread, dir)
		}
		return p
	}
	live, alone := projectFiles(dir)
	for _, file := range live {
		// A live file last written before since holds no line since, nor its rotated one, older.
		if fi, err := os.Stat(file); err == nil && fi.ModTime().Before(since) {
			continue
		}
		r, err := ReadSince(file, since)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			p.Unread = append(p.Unread, file)
			continue
		}
		p.Lists = append(p.Lists, r.Entries)
		p.Unread = append(p.Unread, r.Unread...)
	}
	for _, file := range alone {
		es, err := readAlone(file+".1", since)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			p.Unread = append(p.Unread, file+".1")
		case len(es) > 0:
			p.Lists = append(p.Lists, es)
		}
	}
	return p
}

// readAlone are the lines since since of name, a project's rotated file with no live one beside
// it, read as a rotated file (readRotated) with no wait for a live one: a project's file is
// rotated by its door alone, never by logrotate, so no new live file is on its way.
func readAlone(name string, since time.Time) ([]Entry, error) {
	f, err := openRegular(name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if len(heldLog{rotated: []held{{name, f}}}.within(since)) == 0 {
		return nil, nil
	}
	var r Read
	err = r.readFile(held{name, f}, since)
	return r.Entries, err
}

// Merge is lists' lines as one, by time, each list's in its own order: a line that does not
// parse, or has no time, takes the time of the line before it in its list; lines of one time
// in the order of their lists.
func Merge(lists ...[]Entry) []Entry {
	// head is a list's next line, its time t read once (at): a line that does not parse, or has
	// none, keeps the time of the line before it.
	type head struct {
		es []Entry
		i  int
		t  time.Time
	}
	at := func(h *head) {
		if t, ok := h.es[h.i].Line.When(); h.es[h.i].Parsed && ok {
			h.t = t
		}
	}
	heads := make([]*head, 0, len(lists))
	n := 0
	for _, es := range lists {
		if len(es) > 0 {
			h := &head{es: es}
			at(h)
			heads = append(heads, h)
			n += len(es)
		}
	}
	if len(heads) == 1 {
		return heads[0].es
	}
	out := make([]Entry, 0, n)
	for len(out) < n {
		var best *head
		for _, h := range heads {
			if h.i < len(h.es) && (best == nil || h.t.Before(best.t)) {
				best = h
			}
		}
		out = append(out, best.es[best.i])
		if best.i++; best.i < len(best.es) {
			at(best)
		}
	}
	return out
}
