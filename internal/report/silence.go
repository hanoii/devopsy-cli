package report

import (
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Silence is one clock for the sessions a runner has open on it: once
// nothing came from any of them for its first duration, it says one
// line naming each, then again at twice that silence each time, at most
// its most duration between two lines. Any byte, and a session's
// opening, start the count over. A write only stores its time, so a
// session's bytes never wait on the clock; a goroutine of its own looks
// when a line would be due.
type Silence struct {
	l           *Logger
	first, most time.Duration
	// words is the line for the sessions open, each by its name, silent for d: the caller's.
	words func(from []string, d time.Duration) string
	// now is the clock it reads: time.Now, a test's own.
	now func() time.Time
	// heard is the time of the last byte or opening, in nanoseconds since the epoch.
	heard atomic.Int64
	wake  chan struct{}
	done  chan struct{}
	ended chan struct{}

	// mu is held while a line is said, so Stop waits for it, and over what follows.
	mu      sync.Mutex
	open    []*Hearing
	from    int64 // the heard time the lines said count from
	said    int   // lines said of the silence from from
	stopped bool
}

// Hearing is one session open on a Silence, named by name.
type Hearing struct {
	s    *Silence
	name string
}

// Silence starts a clock that says, through l, the words of the
// sessions open on it once they sent nothing for first, then at twice
// the silence each time, at most most between two lines (silenceDue).
// Stop ends it.
func (l *Logger) Silence(first, most time.Duration, words func(from []string, d time.Duration) string) *Silence {
	s := newSilence(l, first, most, words, time.Now)
	go s.run()
	return s
}

// newSilence is a Silence on the clock now, its goroutine not started.
func newSilence(l *Logger, first, most time.Duration, words func([]string, time.Duration) string, now func() time.Time) *Silence {
	s := &Silence{l: l, first: first, most: most, words: words, now: now, wake: make(chan struct{}, 1), done: make(chan struct{}), ended: make(chan struct{})}
	s.hear()
	return s
}

// silenceDue is how long one silence lasts when its line n (from 0) is
// due: first, then twice the silence before each time, adding most at
// most.
func silenceDue(n int, first, most time.Duration) time.Duration {
	d := first
	for range n {
		d += min(d, most)
	}
	return d
}

// Open opens a session named name on the clock, which counts again from now.
func (s *Silence) Open(name string) *Hearing {
	h := &Hearing{s: s, name: name}
	s.mu.Lock()
	s.open = append(s.open, h)
	s.mu.Unlock()
	s.hear()
	// The goroutine may sleep for a silence with nothing open: it looks again.
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return h
}

// Writer is w, each write heard by the clock first.
func (h *Hearing) Writer(w io.Writer) io.Writer { return heardWriter{s: h.s, w: w} }

// Close closes the session: the clock no longer names it.
func (h *Hearing) Close() {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	h.s.open = slices.DeleteFunc(h.s.open, func(o *Hearing) bool { return o == h })
}

type heardWriter struct {
	s *Silence
	w io.Writer
}

func (w heardWriter) Write(p []byte) (int, error) {
	w.s.hear()
	return w.w.Write(p)
}

func (s *Silence) hear() { s.heard.Store(s.now().UnixNano()) }

// Stop ends the clock for good, once a line being said is: none comes after it returns.
func (s *Silence) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.stopped = true
		close(s.done)
	}
}

// due is the line due at now, if any, counting it said, and how long
// until the clock should look again. Its caller holds mu.
func (s *Silence) due(now time.Time) (line string, next time.Duration) {
	if heard := s.heard.Load(); heard != s.from {
		s.from, s.said = heard, 0
	}
	if s.stopped || len(s.open) == 0 {
		return "", s.first
	}
	from := time.Unix(0, s.from)
	if at := from.Add(silenceDue(s.said, s.first, s.most)); now.Before(at) {
		return "", at.Sub(now)
	}
	names := make([]string, len(s.open))
	for i, h := range s.open {
		names[i] = h.name
	}
	line = s.words(names, now.Sub(from))
	s.said++
	return line, from.Add(silenceDue(s.said, s.first, s.most)).Sub(now)
}

// run looks when a line would be due, says it, and sleeps until the
// next, or until a session opens or Stop.
func (s *Silence) run() {
	defer close(s.ended)
	t := time.NewTimer(s.first)
	defer t.Stop()
	for {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return
		}
		line, next := s.due(s.now())
		if line != "" {
			s.l.Info(line)
		}
		s.mu.Unlock()
		t.Reset(next)
		select {
		case <-t.C:
		case <-s.wake:
		case <-s.done:
			return
		}
	}
}
