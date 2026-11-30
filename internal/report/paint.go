package report

import (
	"bytes"
	"fmt"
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

var (
	composeDone = regexp.MustCompile(`^ (Container|Network|Image|Volume) .* (Started|Healthy|Created|Running|Built|Recreated|Unpaused|Resumed)\s*$`)
	composeStep = regexp.MustCompile(`^ (Container|Network|Image|Volume) .* (Creating|Starting|Stopping|Stopped|Paused|Pausing|Removing|Removed|Waiting|Building|Recreate|Recreating|Exited|Killing|Killed)\s*$`)
)

// Paint colors one line for a terminal, by what it starts with, never by
// its words: devopsy's error red, warning yellow, info cyan, debug and
// trace dim, a Bar dim with its text plain and a command bold; Compose's
// progress green when done and dim on the way (a resource line and its
// state). Another tool's lines, an error among them, and anything else
// stay as they are, as does a line that carries colors already.
func Paint(line string) string {
	if line == "" || strings.Contains(line, "\x1b[") {
		return line
	}
	switch {
	case strings.HasPrefix(line, Head(ErrorLevel)):
		return Colored(ErrorLevel, line)
	case strings.HasPrefix(line, Head(WarnLevel)):
		return Colored(WarnLevel, line)
	case strings.HasPrefix(line, Head(DebugLevel)), strings.HasPrefix(line, Head(TraceLevel)):
		return Colored(DebugLevel, line)
	case line == strings.TrimRight(Bar, " ") || strings.HasPrefix(line, Bar):
		return paintBar(line[:min(len(line), len(Bar))], line[min(len(line), len(Bar)):])
	case strings.HasPrefix(line, Prefix):
		return Colored(InfoLevel, line)
	case composeDone.MatchString(line):
		return green + line + reset
	case composeStep.MatchString(line):
		return dim + line + reset
	}
	return line
}

// Colored is s in the color Paint gives a line of level l: an error's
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

// PaintBar is text after its bar (BarMark), as Paint colors a Bar line:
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

// Command is cmd, a command offered after "$ ", in the bold Paint gives
// it.
func Command(cmd string) string {
	if cmd == "" {
		return cmd
	}
	return bold + cmd + reset
}

// Session is the writer for another machine's lines on their way to w, the operator's terminal
// (a session's, a release's log): every line passes through it as it arrives, escaped as Copyable
// shows a control character (sessionSafe) but for what a progress display uses (a tab, a carriage
// return, colors, the cursor's moves, a line's erasing), the lines its devopsy says marked with
// from, the machine's name (none for ""), so a fix it offers is never taken for one of this
// devopsy's, and, with color, painted (Paint): the lines devopsy on a server says, and Compose's
// around them. Partial lines (progress with carriage returns, a prompt) go through as they come,
// but for an escape or a character a write cut, held until whole; Flush writes what is left of
// a last line.
func Session(w io.Writer, color bool, from string) *ColorWriter {
	return &ColorWriter{w: w, color: color, from: from}
}

// Painted is the writer for another machine's lines through a pipe with color forced: painted
// alone (Paint), every byte as it came, a dump's included.
func Painted(w io.Writer) *ColorWriter { return &ColorWriter{w: w, color: true, raw: true} }

// ColorWriter is Session's writer, and Painted's.
type ColorWriter struct {
	w     io.Writer
	color bool
	raw   bool
	from  string
	mu    sync.Mutex
	line  []byte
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
	// A partial line that is not the start of something painted or marked goes through now:
	// progress output, prompts. Its end, when a write cut an escape or a character, waits.
	if len(c.line) > 0 && !bytes.HasPrefix(c.line, []byte(Prefix)) && !bytes.HasPrefix(c.line, []byte(" ")) && len(c.line) > len(Prefix) {
		whole := len(c.line)
		if !c.raw {
			whole -= cutTail(c.line)
		}
		if _, err := io.WriteString(c.w, c.safe(string(c.line[:whole]), true)); err != nil {
			return n, err
		}
		c.line = append([]byte(nil), c.line[whole:]...)
	}
	return n, nil
}

func (c *ColorWriter) emit(line []byte, newline bool) error {
	text := bytes.TrimRight(line, "\r")
	out := c.render(string(text)) + string(line[len(text):])
	if newline {
		out += "\n"
	}
	_, err := io.WriteString(c.w, out)
	return err
}

// render is one whole line as the terminal gets it: safe, a line devopsy says there marked first
// and painted.
func (c *ColorWriter) render(line string) string {
	lead, rest := leadingCSIs(line)
	if c.from != "" && strings.HasPrefix(rest, Prefix) {
		return c.mark() + lead + c.paint(c.safe(rest, false))
	}
	return c.paint(c.safe(line, true))
}

func (c *ColorWriter) paint(s string) string {
	if c.color {
		return Paint(s)
	}
	return s
}

// mark is what goes before a line devopsy says on another machine: its name.
func (c *ColorWriter) mark() string {
	if c.color {
		return dim + c.from + ":" + reset + " "
	}
	return c.from + ": "
}

// safe is s with every control character and every byte that is no UTF-8 escaped (\x1b), but a
// tab, a carriage return and an escape sequence a progress display uses (sessionCSI); and where
// the cursor may be back at a line's start (after a carriage return or a cursor's move, at s's
// start too with first), a line devopsy says marked (mark).
func (c *ColorWriter) safe(s string, first bool) string {
	if c.raw {
		return s
	}
	var b strings.Builder
	start := first
	for i := 0; i < len(s); {
		if start && c.from != "" && strings.HasPrefix(s[i:], Prefix) {
			b.WriteString(c.mark())
		}
		start = false
		if n := sessionCSI(s[i:]); n > 0 {
			b.WriteString(s[i : i+n])
			i += n
			start = true
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\r':
			b.WriteByte('\r')
			start = true
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case isControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// sessionCSI is the length of the escape sequence a progress display uses at s's start, 0 for
// none: a color (m), a cursor's move (A, B, C, D, G), a line's erasing (K), the cursor hidden or
// shown (?25l, ?25h). Anything else (a screen's erasing, a title, a clipboard write, a DCS, a
// reset) is escaped.
func sessionCSI(s string) int {
	if !strings.HasPrefix(s, "\x1b[") {
		return 0
	}
	i := 2
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ';' || s[i] == '?') {
		i++
	}
	if i == len(s) {
		return 0
	}
	params := s[2:i]
	switch final := s[i]; {
	case strings.Contains(params, "?"):
		if params == "?25" && (final == 'l' || final == 'h') {
			return i + 1
		}
	case strings.IndexByte("mABCDGK", final) >= 0:
		return i + 1
	}
	return 0
}

// leadingCSIs splits line's escape sequences a progress display uses (sessionCSI) from its start.
func leadingCSIs(line string) (lead, rest string) {
	i := 0
	for n := sessionCSI(line[i:]); n > 0; n = sessionCSI(line[i:]) {
		i += n
	}
	return line[:i], line[i:]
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

// Flush writes what is left of a last line without a newline.
func (c *ColorWriter) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.line) > 0 {
		_ = c.emit(c.line, false)
		c.line = nil
	}
}
