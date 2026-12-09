package report

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// The palette, one place for devopsy's own lines and the session lines
// Session sees.
const (
	reset    = "\033[0m"
	red      = "\033[0;31m"
	yellow   = "\033[0;33m"
	cyan     = "\033[0;36m"
	green    = "\033[0;32m"
	dim      = "\033[2m"
	bold     = "\033[1m"
	boldCyan = "\033[1;36m"
)

// Compose's progress line: a resource and its state, the resource a kind
// and its name, or at 2.39.3 a service's name alone (` cache Pulling`,
// ` app  Built`).
var (
	composeDone = regexp.MustCompile(`^ ((Container|Network|Image|Volume) .*|[\w.-]+) +(Started|Healthy|Created|Running|Built|Pulled|Recreated|Unpaused|Resumed)\s*$`)
	composeStep = regexp.MustCompile(`^ ((Container|Network|Image|Volume) .*|[\w.-]+) +(Creating|Starting|Stopping|Stopped|Paused|Pausing|Removing|Removed|Waiting|Building|Pulling|Recreate|Recreating|Exited|Killing|Killed)\s*$`)
)

// PaintOwn colors one of devopsy's own lines for a terminal (the operator's, or one a server's
// devopsy proved), by what it starts with, never by its words: an error red, a warning yellow,
// info cyan, debug and trace dim, a Bar dim with its text plain and a command bold. Anything else
// stays as it is, as does a line that carries colors already.
func PaintOwn(line string) string {
	if line == "" || strings.Contains(line, "\x1b[") {
		return line
	}
	return paintRuns(ownRuns(line))
}

// PaintOther colors a line of a server's that no proof made devopsy's, as Compose's progress
// alone: a resource's step green when done and dim on the way. Anything else, a line starting
// as devopsy's among them, stays as it is: a build, a step or a container prints those words too.
func PaintOther(line string) string {
	if line == "" || strings.Contains(line, "\x1b[") {
		return line
	}
	switch {
	case composeDone.MatchString(line):
		return green + line + reset
	case composeStep.MatchString(line):
		return dim + line + reset
	}
	return line
}

// A run is text in one style, "" for none.
type run struct{ style, text string }

// ownRuns is line in the runs PaintOwn colors it with.
func ownRuns(line string) []run {
	switch {
	case strings.HasPrefix(line, Head(ErrorLevel)):
		return []run{{red, line}}
	case strings.HasPrefix(line, Head(WarnLevel)):
		return []run{{yellow, line}}
	case strings.HasPrefix(line, Head(DebugLevel)), strings.HasPrefix(line, Head(TraceLevel)):
		return []run{{dim, line}}
	case line == strings.TrimRight(Bar, " ") || strings.HasPrefix(line, Bar):
		bar, text := line[:min(len(line), len(Bar))], line[min(len(line), len(Bar)):]
		if lead, cmd, ok := SplitCmd(text); ok {
			return []run{{dim, bar}, {"", lead}, {bold, cmd}}
		}
		return []run{{dim, bar}, {"", text}}
	case strings.HasPrefix(line, Prefix):
		return []run{{cyan, line}}
	}
	return []run{{"", line}}
}

// paintRuns is rs with each run's style, reset after it.
func paintRuns(rs []run) string {
	var b strings.Builder
	for _, r := range rs {
		if r.style != "" && r.text != "" {
			b.WriteString(r.style + r.text + reset)
		} else {
			b.WriteString(r.text)
		}
	}
	return b.String()
}

// Colored is s in the color PaintOwn gives a line of level l: an error's
// red, a warning's yellow, info cyan, debug and trace dim. A report laid
// out apart from Lines (a table of entries) colors its messages with it,
// as devopsy's own lines show.
func Colored(l Level, s string) string {
	color := map[Level]string{ErrorLevel: red, WarnLevel: yellow, InfoLevel: cyan, DebugLevel: dim, TraceLevel: dim}[l]
	if s == "" {
		return s
	}
	return color + s + reset
}

// PaintBar is text after its bar (BarMark), as PaintOwn colors a Bar line:
// the bar dim, its text plain, a command bold.
func PaintBar(text string) string {
	if text == "" {
		return paintBar(strings.TrimRight(BarMark, " "), "")
	}
	return paintBar(BarMark, text)
}

// paintBar is bar dim, then text plain, a command in it bold.
func paintBar(bar, text string) string {
	if lead, cmd, ok := SplitCmd(text); ok {
		return dim + bar + reset + lead + Command(cmd)
	}
	return dim + bar + reset + text
}

// Command is cmd, a command offered after "$ ", in the bold PaintOwn
// gives it.
func Command(cmd string) string {
	if cmd == "" {
		return cmd
	}
	return bold + cmd + reset
}

// Painted is the writer and the sink (ProofReader) for another machine's lines through a pipe
// with color forced: a line its devopsy proved painted as devopsy's (PaintOwn), every other
// alone as Compose's progress (PaintOther), every byte as it came, a dump's included. Partial
// lines (progress with carriage returns, a prompt) go through as they come, but one PaintOther
// may color whole; Flush writes what is left of a last line. A terminal gets a Stream instead
// (Terminal).
func Painted(w io.Writer) *ColorWriter { return &ColorWriter{w: w} }

// ColorWriter is Painted's writer.
type ColorWriter struct {
	w    io.Writer
	mu   sync.Mutex
	line []byte
}

func (c *ColorWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			c.line = append(c.line, p...)
			break
		}
		line := append(c.line, p[:i]...)
		c.line = nil
		p = p[i+1:]
		if err := c.emit(line, true); err != nil {
			return n, err
		}
	}
	if len(c.line) > 0 && !paintable(c.line) {
		if _, err := c.w.Write(c.line); err != nil {
			return n, err
		}
		c.line = nil
	}
	return n, nil
}

func (c *ColorWriter) emit(line []byte, newline bool) error {
	text := bytes.TrimRight(line, "\r")
	out := PaintOther(string(text)) + string(line[len(text):])
	if newline {
		out += "\n"
	}
	_, err := io.WriteString(c.w, out)
	return err
}

// Proven writes a line the other machine's devopsy proved, painted as devopsy's, where its frame
// was: after the bytes of a row it came inside.
func (c *ColorWriter) Proven(line string) { c.own("", line) }

// Relayed writes a line the other machine's devopsy passed on proven from another's (its text
// the relay's mark, RelayMark, then the line), the line painted as devopsy's after the mark.
func (c *ColorWriter) Relayed(line string) {
	if mark, rest, ok := strings.Cut(line, " "); ok {
		c.own(mark+" ", rest)
		return
	}
	c.own("", line)
}

func (c *ColorWriter) own(mark, line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	held := string(c.line)
	c.line = nil
	_, _ = io.WriteString(c.w, held+mark+PaintOwn(escapeControls(line))+"\n")
}

// Flush writes what is left of a last line without a newline.
func (c *ColorWriter) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.line) > 0 {
		_ = c.emit(c.line, false)
		c.line = nil
	}
}

// cutTail is how many bytes at b's end a write cut: an escape sequence not ended yet, or a
// character's first bytes.
func cutTail(b []byte) int {
	if i := bytes.LastIndexByte(b, 0x1b); i >= 0 && len(b)-i <= 32 {
		rest := b[i:]
		ended := len(rest) >= 2 && rest[1] != '['
		if !ended {
			for _, x := range rest[min(2, len(rest)):] {
				if x >= 0x40 && x <= 0x7e {
					ended = true
					break
				}
			}
		}
		if !ended {
			return len(rest)
		}
	}
	for n := 1; n <= 3 && n <= len(b); n++ {
		if x := b[len(b)-n]; x >= 0xc0 {
			if !utf8.FullRune(b[len(b)-n:]) {
				return n
			}
			break
		} else if x < 0x80 {
			break
		}
	}
	return 0
}
