package activity

import (
	"compress/gzip"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// Scanned is what Scan kept: the lines, oldest first, and whether older lines were left out (a
// budget filled, a deadline reached, a file that could not be read).
type Scanned struct {
	Lines []string
	Short bool
}

// Scan reads the log at path and its rotated files back to since, the newest first, for what
// keep takes of each line read (a line's bytes as shown), streaming: within budget bytes in
// all (each line's newline counted) and until deadline. Each file is read forward, what it
// keeps in a ring of the budget left, so it gives its newest; a file the budget fills, or one
// that cannot be read, is the last read; a file the deadline cuts gives none, what was read of
// it being its oldest. What is kept is then every line keep takes newer than one point, never
// lines on both sides of a gap. The files are held as ReadSince holds them (holdLog), a
// rotation meanwhile moving names, never the files read. The log missing is an error.
func Scan(path string, since time.Time, budget int, deadline time.Time, keep func(Entry) (string, bool)) (Scanned, error) {
	return scan(path, since, budget, deadline, keep, nil, time.Now)
}

// scan is Scan, moved called after the rotated files are listed (a test's rotation), now its
// clock.
func scan(path string, since time.Time, budget int, deadline time.Time, keep func(Entry) (string, bool), moved func(), now func() time.Time) (Scanned, error) {
	var s Scanned
	h, err := holdLog(path, moved)
	if err != nil {
		return s, err
	}
	defer h.close()
	files := []held{{name: path, f: h.live}}
	for _, f := range slices.Backward(h.rotated) {
		files = append(files, f)
	}
	// newest are the files' kept lines, the newest file's first.
	var newest [][]string
	for i, f := range files {
		if i > 0 {
			if f.f == nil {
				// One not opened: a file reaching the age is a gap, read no further.
				if fi, err := os.Stat(f.name); err != nil || !fi.ModTime().Before(since) {
					s.Short = true
					break
				}
				continue
			}
			if fi, err := f.f.Stat(); err == nil && fi.ModTime().Before(since) {
				continue
			}
		}
		lines, size, full, ended, err := scanFile(f, i > 0, since, budget, deadline, keep, now)
		if ended {
			s.Short = true
			break
		}
		if err != nil {
			s.Short = true
			break
		}
		newest = append(newest, lines)
		budget -= size
		if full {
			s.Short = true
			break
		}
	}
	for _, lines := range slices.Backward(newest) {
		s.Lines = append(s.Lines, lines...)
	}
	return s, nil
}

// scanFile is what keep takes of f's lines since since, oldest first, within budget bytes (its
// newline counted), its size, and whether the budget was full (older lines of it left out);
// ended where now passed deadline before f's end, nothing kept of it then. last keeps a last
// line with no newline (a rotated file, written no more); a .gz file is read decompressed.
func scanFile(f held, last bool, since time.Time, budget int, deadline time.Time, keep func(Entry) (string, bool), now func() time.Time) (lines []string, size int, full, ended bool, err error) {
	var in io.Reader = f.f
	if strings.HasSuffix(f.name, ".gz") {
		z, err := gzip.NewReader(f.f)
		if err != nil {
			return nil, 0, false, false, err
		}
		defer z.Close()
		in = z
	}
	// The ring: lines kept from start on, size their bytes.
	var kept []string
	start := 0
	add := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		for _, e := range parseLogLine(raw) {
			if t, ok := e.Line.When(); e.Parsed && ok && t.Before(since) {
				continue
			}
			line, ok := keep(e)
			if !ok {
				continue
			}
			kept, size = append(kept, line), size+len(line)+1
			for size > budget && start < len(kept) {
				size -= len(kept[start]) + 1
				kept[start] = ""
				start, full = start+1, true
			}
			// What the ring dropped goes once it is half of what it holds.
			if start > len(kept)/2 {
				kept, start = slices.Clone(kept[start:]), 0
			}
		}
	}
	lr := newLineReader(in)
	for {
		if now().After(deadline) {
			return nil, 0, false, true, nil
		}
		raw, _, whole, err := lr.next()
		if err != nil {
			return nil, 0, false, false, err
		}
		if !whole {
			if last {
				add(lr.rest())
			}
			break
		}
		add(raw)
	}
	return kept[start:], size, full, false, nil
}
