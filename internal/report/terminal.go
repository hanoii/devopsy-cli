package report

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

// A Terminal is the operator's terminal while devopsy shows servers' bytes on it (a session's
// streams, Stream) beside its own lines (a Logger's, speak): one writer for all of them, under
// one lock, that only appends. It keeps no position between writes but whose row the cursor is
// in, unended: a server's (open) or the operator's own (operator). The operator's line ends a
// server's row first; a server's cell after anyone else's turn starts a new row with its mark;
// no cursor move a server writes passes, only its colors, so a row the operator reads with no
// mark is this devopsy's own whatever any server wrote.
type Terminal struct {
	mu sync.Mutex
	// open is the server's stream whose row the cursor is in, unended; operator says the
	// operator's own row is unended (a prompt, a progress line).
	open     *Stream
	operator bool
	// colored: a server's colors may still be set, reset before the operator's line.
	colored bool
	// ws are the writers its streams write to: a Logger writing to one of them, or through one
	// (Unwrap), speaks on this terminal. Under terminalsMu.
	ws []io.Writer
}

var (
	terminalsMu sync.Mutex
	tty         = &Terminal{}
	terminals   = []*Terminal{tty}
)

// TTY is the process's terminal: every stream of a session shown at a terminal (stdout, stderr,
// both of a sync's sessions) and every line a Logger writes to one share it.
func TTY() *Terminal { return tty }

// NewTerminal is a terminal of its own, a test's: a Logger writing to a writer one of its
// streams writes to speaks on it.
func NewTerminal() *Terminal {
	t := &Terminal{}
	terminalsMu.Lock()
	terminals = append(terminals, t)
	terminalsMu.Unlock()
	return t
}

// terminalOf is the terminal w writes to: the one a stream of which writes to w or to a writer
// w wraps (Unwrap), else the process's when w ends at a file that is a terminal; nil for none.
func terminalOf(w io.Writer) *Terminal {
	if w == nil {
		return nil
	}
	var chain []io.Writer
	for w != nil && len(chain) < 8 {
		chain = append(chain, w)
		u, ok := w.(interface{ Unwrap() io.Writer })
		if !ok {
			break
		}
		w = u.Unwrap()
	}
	terminalsMu.Lock()
	for _, t := range terminals {
		for _, tw := range t.ws {
			for _, c := range chain {
				if c == tw {
					terminalsMu.Unlock()
					return t
				}
			}
		}
	}
	terminalsMu.Unlock()
	if f, ok := chain[len(chain)-1].(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return tty
	}
	return nil
}

// speak writes text, this devopsy's own, to w: on a terminal under its lock, a server's
// unended row ended first and its colors reset, so the text starts a row of its own.
func speak(w io.Writer, text string) {
	t := terminalOf(w)
	if t == nil {
		_, _ = io.WriteString(w, text)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	pre := ""
	if t.colored {
		pre, t.colored = reset, false
	}
	if t.open != nil {
		pre += "\r\n"
		t.open = nil
	}
	if text != "" {
		// A row erased back to its start is no unended row: a server's mark may go there.
		t.operator = !strings.HasSuffix(text, "\n") && !strings.HasSuffix(text, "\r") && !strings.HasSuffix(text, "\r\x1b[K")
	}
	_, _ = io.WriteString(w, pre+text)
}

// answered says the operator's own row ended on w's terminal without a write of devopsy's (the
// terminal's echo of the Enter that answered a prompt).
func answered(w io.Writer) {
	if t := terminalOf(w); t != nil {
		t.mu.Lock()
		t.operator = false
		t.mu.Unlock()
	}
}

// Speak writes text, this devopsy's own (a progress line), to w as a Logger's lines go: a
// server's unended row on w's terminal ended first.
func Speak(w io.Writer, text string) { speak(w, text) }

// maxMark is the most columns a mark's name takes (markName).
const maxMark = 20

// MarkWidth is how many columns the mark of name takes, before any pad.
func MarkWidth(name string) int { return len(markName(name)) + 3 }

// markName is name as a mark shows it: printable ASCII alone, anything else '?', cut to maxMark
// with a '~' where it was cut.
func markName(name string) string {
	b := []byte(name)
	for i, c := range b {
		if c < 0x21 || c > 0x7e {
			b[i] = '?'
		}
	}
	if len(b) > maxMark {
		b = append(b[:maxMark-1], '~')
	}
	return string(b)
}

// A Stream is one stream of a server's session on a Terminal (its stdout, its stderr): every row
// it writes starts with "@<name>: ", including the rows it breaks itself at the terminal's width,
// with autowrap off around each write, so the terminal never starts a row unmarked. Its colors
// pass; a carriage return, a move to the first column and a line's erasing start its own row
// again, erased, with that row's next cell, so the cursor never rests at the start of a row of
// a server's; every other control character, a bidi control and any other sequence show
// escaped (\x1b, as Copyable shows them).
type Stream struct {
	t     *Terminal
	w     io.Writer
	color bool
	width func() int
	mark  string
	markW int
	// line is a row held whole to be painted (Paint, with color: one devopsy or compose paints
	// by its start); carry an escape or a character a write cut.
	line, carry []byte
	// inRow: the server's row has cells since its start; col is their columns, head its first
	// bytes, whose leading marks (a relay's, Relay) go again on a row continued; restart says
	// the row starts again, erased, at its next cell.
	inRow   bool
	col     int
	head    []byte
	restart bool
	// sgr is the server's colors since its last reset, written again after each mark.
	sgr string
	// fresh: nothing of this write was shown yet, so its first cell never continues a row on
	// trust (the terminal's echo of the operator's typing may have moved the cursor).
	fresh bool
}

// Stream is the stream of the server named name writing to w, its rows marked "@<name>: "
// (markName) padded to pad columns (a sync's two servers' marks alike), dim with color, which
// also paints its lines (Paint); width is the terminal's columns, read at each write (0 for
// unknown: no row broken).
func (t *Terminal) Stream(w io.Writer, name string, pad int, color bool, width func() int) *Stream {
	text := layout.Pad("@"+markName(name)+":", pad-1)
	s := &Stream{t: t, w: w, color: color, width: width, markW: layout.Width(text) + 1}
	if color {
		s.mark = reset + dim + text + reset + " "
	} else {
		s.mark = reset + text + " "
	}
	terminalsMu.Lock()
	t.ws = append(t.ws, w)
	terminalsMu.Unlock()
	return s
}

const (
	autowrapOff = "\x1b[?7l"
	autowrapOn  = "\x1b[?7h"
	eraseRight  = "\x1b[K"
)

func (s *Stream) Write(p []byte) (int, error) {
	t := s.t
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	data := append(s.carry, p...)
	cut := len(data) - cutTail(data)
	s.carry = append([]byte(nil), data[cut:]...)
	data = data[:cut]
	s.fresh = true
	var out strings.Builder
	for len(data) > 0 {
		i := strings.IndexByte(string(data), '\n')
		if i < 0 {
			s.line = append(s.line, data...)
			break
		}
		line := append(s.line, data[:i+1]...)
		s.line = nil
		data = data[i+1:]
		out.WriteString(s.render(s.paintLine(line, true)))
	}
	// A partial row goes now, but one with color that a Paint may color whole (devopsy's,
	// compose's).
	if len(s.line) > 0 && !(s.color && paintable(s.line)) {
		out.WriteString(s.render(string(s.line)))
		s.line = nil
	}
	if out.Len() == 0 {
		return n, nil
	}
	_, err := io.WriteString(s.w, autowrapOff+out.String()+autowrapOn)
	return n, err
}

// Flush writes what the stream holds and ends its row, its colors reset: what the operator
// writes next starts a row of its own.
func (s *Stream) Flush() {
	t := s.t
	t.mu.Lock()
	defer t.mu.Unlock()
	out := ""
	s.fresh = true
	if len(s.line)+len(s.carry) > 0 {
		out = s.render(s.paintLine(s.line, false)) + s.render(escapeControls(string(s.carry)))
		s.line, s.carry = nil, nil
	}
	if t.open == s {
		if t.colored {
			out += reset
			t.colored = false
		}
		out += "\r\n"
		t.open = nil
	}
	s.inRow, s.col, s.head, s.restart, s.sgr = false, 0, nil, false, ""
	if out != "" {
		_, _ = io.WriteString(s.w, autowrapOff+out+autowrapOn)
	}
}

// paintable says whether a partial row may be painted whole once it ends: it starts as a
// devopsy line or a compose step does, and is short.
func paintable(line []byte) bool {
	l := string(line)
	return len(l) <= 4096 && (strings.HasPrefix(l, Prefix) || strings.HasPrefix(l, " ") || strings.HasPrefix(Prefix, l))
}

// paintLine is line (its newline, if any, last) painted with color (Paint), its carriage
// returns kept at the end.
func (s *Stream) paintLine(line []byte, newline bool) string {
	text := string(line)
	nl := ""
	if newline && strings.HasSuffix(text, "\n") {
		text, nl = text[:len(text)-1], "\n"
	}
	body := strings.TrimRight(text, "\r")
	if s.color {
		body = Paint(body)
	}
	return body + text[len(strings.TrimRight(text, "\r")):] + nl
}

// innerMarks are the marks a row's text starts with, a relay's (Relay): "@<name>: ", one or
// more.
var innerMarks = regexp.MustCompile(`^(@[!-~]{1,40}: +)+`)

// maxHead is how much of a row's start a stream keeps for its inner marks.
const maxHead = 128

// render is text as the terminal gets it from the stream, with t's lock held.
func (s *Stream) render(text string) string {
	t := s.t
	width := 0
	if s.width != nil {
		width = s.width()
	}
	var b strings.Builder
	// newRow starts a row of the server's: whoever's row the cursor is in ended, the mark from
	// the row's first column, the server's colors, and a row continued, its inner marks.
	newRow := func(continued bool) {
		if t.open != nil || t.operator {
			b.WriteString("\r\n")
		}
		t.open, t.operator = s, false
		b.WriteString("\r" + s.mark + s.sgr)
		s.col = 0
		if continued {
			if inner := innerMarks.Find(s.head); inner != nil && (width == 0 || s.markW+len(inner) < width) {
				b.Write(inner)
				s.col = len(inner)
			}
		} else {
			s.head = nil
		}
	}
	cell := func(c string, w int) {
		switch {
		case s.restart && t.open == s:
			b.WriteString("\r" + s.mark + s.sgr + eraseRight)
			s.col, s.head = 0, nil
		case s.restart, t.open != s, s.fresh:
			// A row continued after another's turn, or in a later write, starts a new row.
			newRow(s.inRow && !s.restart)
		}
		s.restart, s.fresh = false, false
		if width > 0 && s.col > 0 && s.markW+s.col+w > width {
			b.WriteString("\r\n")
			t.open = nil
			newRow(true)
		}
		b.WriteString(c)
		s.col += w
		s.inRow = true
		if len(s.head) < maxHead {
			s.head = append(s.head, c...)
		}
	}
	cells := func(text string) {
		for _, r := range text {
			cell(string(r), 1)
		}
	}
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\n':
			switch {
			case t.open == s:
				b.WriteString("\r\n")
				t.open = nil
			case !s.inRow:
				// An empty row is marked too.
				newRow(false)
				b.WriteString("\r\n")
				t.open = nil
			}
			s.inRow, s.col, s.head, s.restart = false, 0, nil, false
			i++
			continue
		case c == '\r':
			s.restart = s.inRow
			i++
			continue
		case c == '\t':
			// To the next stop counted from the mark, once the row is placed.
			cell(" ", 1)
			for s.col%8 != 0 {
				cell(" ", 1)
			}
			i++
			continue
		case c == 0x1b:
			n, params, final := csi(text[i:])
			switch {
			case n == 0:
				cells(`\x1b`)
				i++
				continue
			case final == 'm' && !strings.Contains(params, "?") && n <= 32:
				seq := text[i : i+n]
				if params == "" || params == "0" {
					s.sgr = ""
				} else if len(s.sgr) < 256 {
					s.sgr += seq
				}
				// Written now on the server's own row, else after its next mark.
				if t.open == s && !s.restart {
					b.WriteString(seq)
					t.colored = true
				}
			case final == 'K' && (params == "1" || params == "2"), final == 'G' && (params == "" || params == "1"):
				s.restart = s.inRow
			case final == 'K' && (params == "" || params == "0"):
			default:
				cells(escapeControls(text[i : i+n]))
			}
			i += n
			continue
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			cells(fmt.Sprintf(`\x%02x`, c))
		case isControl(r):
			cells(fmt.Sprintf(`\x%02x`, r))
		case bidi(r):
			cells(fmt.Sprintf(`\u%04x`, r))
		default:
			cell(text[i:i+n], uniseg.StringWidth(text[i:i+n]))
		}
		i += n
	}
	if s.sgr != "" && t.open == s {
		t.colored = true
	}
	return b.String()
}

// bidi says whether r is a bidirectional embedding, override or isolate, which reorders what
// follows it on the row.
func bidi(r rune) bool { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }

// csi is the length of the CSI sequence at s's start (ESC [ params final), its parameters and
// final byte, 0 for none: parameters digits, ';', ':' and '?' alone, a final byte of '@' to '~'.
func csi(s string) (n int, params string, final byte) {
	if !strings.HasPrefix(s, "\x1b[") {
		return 0, "", 0
	}
	i := 2
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ';' || s[i] == ':' || s[i] == '?') {
		i++
	}
	if i == len(s) || s[i] < '@' || s[i] > '~' {
		return 0, "", 0
	}
	return i + 1, s[2:i], s[i]
}

// Relay is w with every row of what is written to it marked "@<name>: " (markName), a line
// prefixer that keeps no state but whether a row has started: a mark before a row's first byte,
// after a newline, a carriage return, a move to the first column or a line's erasing (what a
// Stream takes for a row's start). What it relays is escaped where it is shown (a Stream on the
// operator's terminal), never here, and nothing of its own but the marks is written: a sync's
// push relays what the child's server says, so a row of the child's shows @<parent>: @<child>:,
// never as the parent's.
func Relay(w io.Writer, name string) io.Writer {
	return &relay{w: w, mark: "@" + markName(name) + ": ", start: true}
}

type relay struct {
	mu    sync.Mutex
	w     io.Writer
	mark  string
	start bool
	carry []byte
}

func (r *relay) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	data := append(r.carry, p...)
	cut := len(data) - cutTail(data)
	r.carry = append([]byte(nil), data[cut:]...)
	text := string(data[:cut])
	var b strings.Builder
	for i := 0; i < len(text); {
		c := text[i]
		if c == '\n' || c == '\r' {
			b.WriteByte(c)
			r.start = true
			i++
			continue
		}
		if c == 0x1b {
			if k, params, final := csi(text[i:]); k > 0 && (final == 'K' && (params == "1" || params == "2") || final == 'G' && (params == "" || params == "1")) {
				b.WriteString(text[i : i+k])
				r.start = true
				i += k
				continue
			}
		}
		if r.start {
			b.WriteString(r.mark)
			r.start = false
		}
		b.WriteByte(c)
		i++
	}
	if b.Len() == 0 {
		return n, nil
	}
	_, err := io.WriteString(r.w, b.String())
	return n, err
}
