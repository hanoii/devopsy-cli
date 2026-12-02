package activity

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Entry is one line as read: its bytes as the file holds them, and the line they parse to
// (Parsed false for one that does not, shown by its bytes).
type Entry struct {
	Raw    string
	Line   Line
	Parsed bool
}

// Read is what ReadSince found: the lines in the files' order, oldest first, and the rotated
// files it could not read (another version's, or one the reader may not open).
type Read struct {
	Entries []Entry
	Unread  []string
}

// maxRead caps a line as read: longer is no line of devopsy's, kept to its first bytes.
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
	if err := r.readFile(path, since); err != nil {
		return r, err
	}
	return r, nil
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

// readFile adds the lines of file since since, a .gz one decompressed.
func (r *Read) readFile(file string, since time.Time) error {
	f, err := os.Open(file)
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
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), maxRead)
	var entries []Entry
	for sc.Scan() {
		raw := sc.Text()
		if strings.TrimSpace(raw) == "" {
			continue
		}
		e := Parse(raw)
		if t, ok := e.Line.When(); e.Parsed && ok && t.Before(since) {
			continue
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	r.Entries = append(r.Entries, entries...)
	return nil
}

// Parse is raw, one line of the log, as read.
func Parse(raw string) Entry {
	e := Entry{Raw: raw}
	e.Parsed = json.Unmarshal([]byte(raw), &e.Line) == nil
	return e
}
