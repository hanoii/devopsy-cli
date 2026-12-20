package activity

import (
	"io"
	"slices"
	"time"
)

// Scanned is what Scan kept: the lines, oldest first, and why lines were left out, if they were
// (Cut), Unread naming the file that did not read for CutUnread; Live says the cut came in the
// live log, which then gives none: the newest lines left out, not only older ones.
type Scanned struct {
	Lines  []string
	Cut    Cut
	Unread string
	Live   bool
}

// Cut is why a scan left older lines out.
type Cut int

const (
	// Whole: nothing within the age left out.
	Whole Cut = iota
	// CutBudget: the budget filled.
	CutBudget
	// CutDeadline: the deadline came.
	CutDeadline
	// CutUnread: a rotated file within the age, or the log's directory, did not read.
	CutUnread
)

// Scan reads the log at path and its rotated files back to since, the newest first, for what
// keep takes of each line read (a line's bytes as shown), streaming: within budget bytes in
// all (each line's newline counted) and until deadline. Each file is read forward, what it
// keeps in a ring of the budget left, so it gives its newest; a file the budget fills, or one
// that cannot be read, is the last read; a file the deadline cuts gives none, what was read of
// it being its oldest. What is kept is then every line keep takes newer than one point, never
// lines on both sides of a gap. The files are held and chosen as ReadSince holds and chooses
// them (holdLog, heldLog.within), a rotation meanwhile moving names, never the files read. The
// log missing is an error.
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
	past := func() bool { return now().After(deadline) }
	// newest are the files' kept lines, the newest file's first.
	var newest [][]string
	r := ring{budget: budget}
	_, stopped, err := eachLine(h.live, since, false, past, r.add(keep))
	if stopped || err != nil {
		s.Cut, s.Live = CutDeadline, true
		if err != nil {
			s.Cut, s.Unread = CutUnread, path
		}
		return s, nil
	}
	newest, budget = append(newest, r.lines()), budget-r.size
	for _, f := range slices.Backward(h.within(since)) {
		if r.full {
			break
		}
		if f.f == nil {
			s.Cut, s.Unread = CutUnread, f.name
			break
		}
		r = ring{budget: budget}
		err := readRotated(f, func(in io.Reader) error {
			_, stopped, err = eachLine(in, since, true, past, r.add(keep))
			return err
		})
		if err != nil {
			s.Cut, s.Unread = CutUnread, f.name
			break
		}
		if stopped {
			s.Cut = CutDeadline
			break
		}
		newest, budget = append(newest, r.lines()), budget-r.size
	}
	if r.full && s.Cut == Whole {
		s.Cut = CutBudget
	}
	// A directory not listed hid every rotated file: a gap past the live log.
	if s.Cut == Whole && h.unlisted != "" {
		s.Cut, s.Unread = CutUnread, h.unlisted
	}
	for _, lines := range slices.Backward(newest) {
		s.Lines = append(s.Lines, lines...)
	}
	return s, nil
}

// ring keeps the newest of what a file's read takes within budget bytes (each line's newline
// counted): size its bytes, full once it dropped one.
type ring struct {
	kept        []string
	start, size int
	budget      int
	full        bool
}

// add is the ring's taker of entries through keep.
func (r *ring) add(keep func(Entry) (string, bool)) func(Entry) {
	return func(e Entry) {
		line, ok := keep(e)
		if !ok {
			return
		}
		r.kept, r.size = append(r.kept, line), r.size+len(line)+1
		for r.size > r.budget && r.start < len(r.kept) {
			r.size -= len(r.kept[r.start]) + 1
			r.kept[r.start] = ""
			r.start, r.full = r.start+1, true
		}
		// What the ring dropped goes once it is half of what it holds.
		if r.start > len(r.kept)/2 {
			r.kept, r.start = slices.Clone(r.kept[r.start:]), 0
		}
	}
}

// lines are what the ring kept, oldest first.
func (r *ring) lines() []string { return r.kept[r.start:] }
