package activity

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ProjectsDir is the directory of the projects' files, beside the log: the deploy user's, which
// no project user reaches. The door writes a project user's lines to that project's file
// (ProjectFile), never the log, and the admin's reader reads them with it (ReadSince, Merge).
const ProjectsDir = Dir + "/projects"

// ProjectSuffix ends a project's file's name; its rotated file adds ".1".
const ProjectSuffix = ".log"

// ProjectFile is the file under dir of the lines of the project user named name: its project's
// id, its login while it has none, which never reads as an id.
func ProjectFile(dir, name string) string { return filepath.Join(dir, name+ProjectSuffix) }

// DoorLines is a project's lines an hour where its entry sets no activity-lines.
const DoorLines = 200

// Project is a project's file as the door writes it (Turn), its lock the file itself, held by
// the caller (pathlock.Take on its path).
type Project struct {
	// Path is the project's file (ProjectFile).
	Path string
	// Lines is the lines it takes in a clock hour (UTC), not-written lines aside.
	Lines int
	// MaxSize is the size past which it is rotated at an hour's first line, one older file
	// kept (Path.1); none for 0.
	MaxSize int64
	// Unwritten is the server's count of lines not taken (Log.Unwritten), and Syslog the socket
	// a line taken is copied to (Log.Syslog), each "" for none.
	Unwritten, Syslog string
	// clock is a test's, time.Now when nil.
	clock func() time.Time
}

// Fate is what a turn did of its line.
type Fate int

const (
	// Wrote: the line was appended.
	Wrote Fate = iota
	// Held: a counted kind's line whose key the hour holds already, not written.
	Held
	// Capped: past the hour's lines, its not-written line appended in its place.
	Capped
	// CappedHeld: past the hour's lines, and its not-written line is there already.
	CappedHeld
)

// ErrRotated is a turn's answer where it rotated the file at the hour's first line and wrote
// nothing: its caller takes the new file's lock and turns again.
var ErrRotated = errors.New("activity: the project's file was rotated")

// Turn writes l to f, the project's file at p.Path opened and locked by its caller, deciding by
// the lines of the clock hour it holds, read back from its end (hourOf): a counted kind's line
// (Kind.CountKey) whose key the hour holds is not written; under p.Lines lines it is; past them,
// a not-written line in its place (notWritten), only where the hour does not hold its key. At
// the hour's first line, a file past p.MaxSize is renamed p.Path.1 first (ErrRotated). One
// write, synced, starting with a newline where the file's last line has none (a write cut by a
// full disk), so a cut line never joins the next. A line the file did not take is counted in
// p.Unwritten, and one taken removes it, as the log's own (Log.Append). Only a line whose write
// went through is copied to syslog (p.Syslog), at once, before the sync: one not taken spends no
// place in the hour, so its copy would be bound by no cap.
func (p Project) Turn(f *os.File, l Line) (Fate, error) {
	now := time.Now()
	if p.clock != nil {
		now = p.clock()
	}
	fail := func(err error) (Fate, error) {
		p.Unwrote()
		return Wrote, err
	}
	b, err := Encode(l, now, MaxDoorLine)
	if err != nil {
		return fail(err)
	}
	fi, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	hour, cut, err := hourOf(f, fi.Size(), now, p.Lines)
	if err != nil {
		return fail(err)
	}
	if len(hour) == 0 && p.MaxSize > 0 && fi.Size() >= p.MaxSize {
		if err := os.Rename(p.Path, p.Path+".1"); err != nil {
			return fail(err)
		}
		return Wrote, ErrRotated
	}
	keys := map[string]bool{}
	n := 0
	for _, h := range hour {
		if k, ok := keyOf(h); ok {
			keys[k] = true
		}
		if h.Kind != KindNotWritten {
			n++
		}
	}
	fate := Wrote
	if k, ok := encodedKey(b); ok && keys[k] {
		return Held, nil
	}
	if n >= p.Lines {
		fate = Capped
		if b, err = Encode(notWritten(l), now, MaxDoorLine); err != nil {
			return fail(err)
		}
		if k, ok := encodedKey(b); ok && keys[k] {
			return CappedHeld, nil
		}
	}
	line := b
	if cut {
		b = append([]byte{'\n'}, b...)
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return fail(err)
	}
	if _, err := f.Write(b); err != nil {
		return fail(err)
	}
	Log{Syslog: p.Syslog}.left(line, true)
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if p.Unwritten != "" {
		_ = os.Remove(p.Unwritten)
	}
	return fate, nil
}

// Unwrote counts one line the project's file did not take in the server's count (Unwritten,
// W0016): one its writer could not even try (the lock's open failing).
func (p Project) Unwrote() { Log{Unwritten: p.Unwritten}.unwritten(1) }

// notWritten is the line that stands for l past its hour's lines: its kind (Capped), and its
// compose verb or its request's class, each from the door's own lists, on its project's level,
// with no op, pid or boot, since it stands for every request of its key in the hour.
func notWritten(l Line) Line {
	nw := Line{T: l.T, As: l.As, Project: l.Project, Kind: KindNotWritten, Phase: PhaseNote, User: l.User, Capped: l.Kind}
	if project, _, ok := strings.Cut(l.Env, "/"); ok {
		nw.Env = project + "/"
	}
	switch l.Kind {
	case KindCompose:
		nw.Verb = l.Verb
	case KindDoorRequest:
		nw.What = l.What
	}
	return nw
}

// keyOf is l's counted key (its kind's CountKey) as a string, false for a kind it does not
// count.
func keyOf(l Line) (string, bool) {
	k, ok := KindOf(l.Kind)
	if !ok || k.CountKey == nil {
		return "", false
	}
	key, ok := k.CountKey(l)
	if !ok {
		return "", false
	}
	b, err := json.Marshal(key)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// encodedKey is the key of the line b encodes, read back as hourOf reads the file's lines: cut
// as it was cut to fit, so the same line written twice has one key.
func encodedKey(b []byte) (string, bool) {
	var l Line
	if json.Unmarshal(bytes.TrimSpace(b), &l) != nil {
		return "", false
	}
	return keyOf(l)
}

// hourBlock is what hourOf reads of a file at a time, back from its end.
const hourBlock = 64 << 10

// hourOf are the lines of now's clock hour (UTC) that f, size bytes long, ends with, newest
// first, read back from its end in blocks until a line of an earlier hour, or past the most the
// hour can hold at lines (each kind and verb or class's not-written line besides, every line at
// most MaxDoorLine); and cut, whether its last byte is no newline. A line that does not parse
// (one cut short) is skipped.
func hourOf(f *os.File, size int64, now time.Time, lines int) (hour []Line, cut bool, err error) {
	if size == 0 {
		return nil, false, nil
	}
	prefix := now.UTC().Format(TimeFormat)[:len("2006-01-02T15")]
	most := int64(lines+maxNotWritten) * MaxDoorLine
	var rest []byte
	for end := size; end > 0 && size-end <= most; {
		start := max(end-hourBlock, 0)
		buf := make([]byte, end-start)
		if _, err := f.ReadAt(buf, start); err != nil {
			return nil, false, err
		}
		if end == size {
			cut = buf[len(buf)-1] != '\n'
		}
		buf = append(buf, rest...)
		end = start
		// The first piece may be a line's end whose start is in the block before.
		i := 0
		if start > 0 {
			i = bytes.IndexByte(buf, '\n') + 1
			if i == 0 {
				rest = buf
				continue
			}
		}
		rest = buf[:i]
		pieces := bytes.Split(bytes.TrimRight(buf[i:], "\n"), []byte{'\n'})
		for j := len(pieces) - 1; j >= 0; j-- {
			for _, e := range parseLogLine(string(pieces[j])) {
				if !e.Parsed {
					continue
				}
				if !strings.HasPrefix(e.Line.T, prefix) {
					return hour, cut, nil
				}
				hour = append(hour, e.Line)
			}
		}
	}
	return hour, cut, nil
}

// maxNotWritten bounds the not-written lines of an hour hourOf reads past its lines: one per
// kind and compose verb or request class, the door's own lists.
const maxNotWritten = 64

// SweepProjects removes the projects' files under dir, and their rotated ones, not written for
// maxAge (none for 0), each under its project's lock tried once (try, which takes the live
// file's lock, false where another holds it): a project's door that waited on it finds its
// path no longer names the file and takes the new one. A file whose lock is held is left for
// the next sweep.
func SweepProjects(dir string, maxAge time.Duration, now time.Time, try func(path string) (unlock func(), ok bool)) {
	if dir == "" || maxAge <= 0 {
		return
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	old := func(path string) bool {
		fi, err := os.Lstat(path)
		return err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > maxAge
	}
	for _, de := range des {
		name := de.Name()
		live, ok := strings.CutSuffix(name, ".1")
		if !strings.HasSuffix(live, ProjectSuffix) || ok && exists(filepath.Join(dir, live)) {
			// A rotated file with its live one beside it goes with that one's turn.
			continue
		}
		path := filepath.Join(dir, live)
		if !ok {
			unlock, taken := try(path)
			if !taken {
				continue
			}
			if old(path) {
				_ = os.Remove(path)
			}
			if old(path + ".1") {
				_ = os.Remove(path + ".1")
			}
			unlock()
			continue
		}
		if old(path + ".1") {
			_ = os.Remove(path + ".1")
		}
	}
}
