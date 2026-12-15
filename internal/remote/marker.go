package remote

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// marks takes the markers a session's script prints for the operator's devopsy out of its
// stderr: a line the session proved (report.ProofReader) that starts with a mark's prefix is
// taken out, and its function called with the rest of it; every other line and byte goes on to
// next. An unproven marker is plain output, shown and logged, and nothing happens: a build, a
// step or a container prints those words too.
type marks struct {
	next  report.Sink
	found []mark
}

// A mark is a marker's prefix and what its line does.
type mark struct {
	prefix string
	fn     func(rest string)
}

func (m *marks) Write(p []byte) (int, error) { return m.next.Write(p) }

func (m *marks) Proven(line string) {
	for _, k := range m.found {
		if rest, ok := strings.CutPrefix(line, k.prefix); ok {
			k.fn(rest)
			return
		}
	}
	m.next.Proven(line)
}

// Relayed passes on a line another server's devopsy proved, which is never this session's marker.
func (m *marks) Relayed(line string) { m.next.Relayed(line) }

// cutLog is a session's log up to its switch (SwitchMarker), where --log puts the server's own
// log (followOutput): once cut, it records nothing more.
type cutLog struct {
	mu  sync.Mutex
	w   report.Sink
	cut bool
}

func (c *cutLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cut {
		return len(p), nil
	}
	return c.w.Write(p)
}

func (c *cutLog) Proven(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cut {
		c.w.Proven(line)
	}
}

func (c *cutLog) Relayed(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cut {
		c.w.Relayed(line)
	}
}

// at ends the log with the switch's anchor, a line of devopsy's, once: the anchor of the log
// SwitchMarker's rest names (LogAnchors), the server's when it names none it knows, and the
// part's tag.
func (c *cutLog) at(rest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cut {
		return
	}
	anchor, tag := LogAnchor, strings.TrimSpace(rest)
	if file, t, ok := strings.Cut(tag, " "); ok && LogAnchors[file] != "" {
		anchor, tag = LogAnchors[file], strings.TrimSpace(t)
	}
	c.w.Proven(anchor + " " + tag)
	c.cut = true
}

// errorWatch passes a session's stderr on, setting seen once a line the session proved is an
// error of devopsy's: an error that reached the operator (Call's ErrorSeen). An unproven one
// is another program's words.
type errorWatch struct {
	next report.Sink
	seen *atomic.Bool
}

func (e *errorWatch) Write(p []byte) (int, error) { return e.next.Write(p) }

func (e *errorWatch) Proven(line string) {
	if strings.HasPrefix(line, report.Line(report.ErrorLevel, "")) {
		e.seen.Store(true)
	}
	e.next.Proven(line)
}

func (e *errorWatch) Relayed(line string) { e.next.Relayed(line) }
