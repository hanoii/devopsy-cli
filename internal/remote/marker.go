package remote

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// LineMarker passes a session's output through to its writers, but takes
// out the first line starting with Prefix (a marker a script prints for
// devopsy, never for people) and calls Found with the rest of it. Its
// writers (Writer) share that state, so a marker that may come on either
// stream (stdout, or stderr once a script follows its output from a file)
// is found once. With Cut, nothing after the marker goes through:
// SwitchMarker's for the release log, which the server has from there on.
type LineMarker struct {
	Prefix string
	Cut    bool
	Found  func(rest string)

	mu    sync.Mutex
	found bool
}

// Writer is one stream through m into w.
func (m *LineMarker) Writer(w io.Writer) *MarkerWriter {
	return &MarkerWriter{m: m, w: w}
}

// MarkerWriter is one stream of a LineMarker.
type MarkerWriter struct {
	m    *LineMarker
	w    io.Writer
	line []byte
}

func (mw *MarkerWriter) Write(p []byte) (int, error) {
	m := mw.m
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(p)
	if m.found {
		if m.Cut {
			mw.line = nil
			return n, nil
		}
		// A line this stream held while the marker came on the other
		// goes first.
		held := mw.line
		mw.line = nil
		_, err := mw.w.Write(append(held, p...))
		return n, err
	}
	for len(p) > 0 && !m.found {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			mw.line = append(mw.line, p...)
			p = nil
			break
		}
		line := append(mw.line, p[:i]...)
		mw.line = nil
		p = p[i+1:]
		text := strings.TrimRight(string(line), "\r")
		k := escapes([]byte(text))
		if rest, ok := strings.CutPrefix(text[k:], m.Prefix); ok {
			// What a terminal's escape left before it (compose's build
			// at a pseudo-terminal ends showing the cursor, no newline)
			// still reaches the terminal.
			if k > 0 {
				if _, err := mw.w.Write([]byte(text[:k])); err != nil {
					return n, err
				}
			}
			m.found = true
			if m.Found != nil {
				m.Found(rest)
			}
			continue
		}
		if _, err := mw.w.Write(append(line, '\n')); err != nil {
			return n, err
		}
	}
	// A partial line that cannot become the marker goes through now
	// (progress output); the rest after the marker as it comes.
	if part := mw.line[escapes(mw.line):]; len(mw.line) > 0 && !strings.HasPrefix(m.Prefix, string(part)) && !bytes.HasPrefix(part, []byte(m.Prefix)) {
		if _, err := mw.w.Write(mw.line); err != nil {
			return n, err
		}
		mw.line = nil
	}
	if m.found && len(p) > 0 && !m.Cut {
		if _, err := mw.w.Write(p); err != nil {
			return n, err
		}
	}
	return n, nil
}

// Proven takes a line the stream's devopsy proved (report.ProofReader): the marker when it starts
// with Prefix, found as on a plain line, else passed on proven, after what the stream held of a
// plain line.
func (mw *MarkerWriter) Proven(line string) { mw.own(line, false) }

// Relayed passes on a line another server's devopsy proved, which is never this stream's marker.
func (mw *MarkerWriter) Relayed(line string) { mw.own(line, true) }

func (mw *MarkerWriter) own(line string, relayed bool) {
	m := mw.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.found && m.Cut {
		mw.line = nil
		return
	}
	if !m.found && !relayed {
		if rest, ok := strings.CutPrefix(line, m.Prefix); ok {
			m.found = true
			if m.Found != nil {
				m.Found(rest)
			}
			return
		}
	}
	if len(mw.line) > 0 {
		_, _ = mw.w.Write(mw.line)
		mw.line = nil
	}
	if sink := report.AsSink(mw.w); relayed {
		sink.Relayed(line)
	} else {
		sink.Proven(line)
	}
}

// escapes is the length of the terminal escapes (CSI: ESC [, parameters,
// a final byte) b starts with; one cut off at its end counts whole, so a
// line holding only that much can still become the marker.
func escapes(b []byte) int {
	i := 0
	for i+1 < len(b) && b[i] == 0x1b && b[i+1] == '[' {
		j := i + 2
		for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
			j++
		}
		if j == len(b) {
			return j
		}
		i = j + 1
	}
	if i+1 == len(b) && b[i] == 0x1b {
		return len(b)
	}
	return i
}

// Flush writes what is left of a last line without a newline.
func (mw *MarkerWriter) Flush() {
	mw.m.mu.Lock()
	defer mw.m.mu.Unlock()
	if len(mw.line) > 0 && !(mw.m.found && mw.m.Cut) {
		_, _ = mw.w.Write(mw.line)
	}
	mw.line = nil
}

// errorWatch passes a stream through as it comes, setting seen once one of its lines is an
// error of devopsy's (its escapes aside): an error that reached the operator (Call's ErrorSeen).
type errorWatch struct {
	w    io.Writer
	seen *atomic.Bool
	line []byte
}

func (e *errorWatch) Write(p []byte) (int, error) {
	head := report.Line(report.ErrorLevel, "")
	for rest := p; len(rest) > 0 && !e.seen.Load(); {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			// Only the line's start matters.
			if len(e.line) < 64 {
				e.line = append(e.line, rest...)
			}
			break
		}
		line := append(e.line, rest[:i]...)
		e.line, rest = nil, rest[i+1:]
		if bytes.HasPrefix(line[escapes(line):], []byte(head)) {
			e.seen.Store(true)
		}
	}
	return e.w.Write(p)
}

// Proven passes on a line the stream's devopsy proved, setting seen when it is an error.
func (e *errorWatch) Proven(line string) {
	if strings.HasPrefix(line, report.Line(report.ErrorLevel, "")) {
		e.seen.Store(true)
	}
	report.AsSink(e.w).Proven(line)
}

// Relayed passes on a line another server's devopsy proved.
func (e *errorWatch) Relayed(line string) { report.AsSink(e.w).Relayed(line) }
