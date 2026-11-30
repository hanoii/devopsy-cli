package report

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/rivo/uniseg"
)

// A Screen is how a server's bytes reach the operator's terminal in a session devopsy drives:
// every row they write starts with the server's mark, by its position on the screen, never by
// what the row says, so a row with no mark is this devopsy's own. The mark goes before the first
// cell after a row's start (a newline, a carriage return, a move to the first column); a line's
// erasing writes it again; a move along the row is dropped, and one up or down stays within the
// rows the server wrote since this devopsy last spoke (operatorSpeaks); every control character,
// a bidi control and any sequence a progress display does not use show escaped (\x1b, as
// Copyable shows them). A row the server writes wider than the terminal is broken there by the
// Screen, never by the terminal, its autowrap off for each write, so each continuation row is
// marked too. One Screen holds both of a session's streams (stdout, stderr), which share the
// terminal's cursor.
type Screen struct {
	mu    sync.Mutex
	color bool
	mark  string
	markW int
	width func() int
	// start: the cursor is at a row's start, the mark owed before the next cell.
	start bool
	col   int
	// row is how far below the frontier (where the server began writing, or this devopsy last
	// spoke) the cursor is, rows the most it went.
	row, rows int
	// sgr is the server's colors since its last reset, written again after a mark.
	sgr     string
	dirty   bool
	writers []*screenWriter
	// bottom: a cell was written on the lowest row the server reached.
	bottom bool
}

// maxMark is the most columns a mark's name takes (markName).
const maxMark = 20

// NewScreen is the Screen of a session with the server named name, its rows marked
// "@<name>: " (markName), padded to pad columns (two servers' marks alike, a sync's), colored
// with color, the terminal's columns read from width at each write (0 for unknown: no break;
// nil for no terminal at all, a relay's on a server, which marks and escapes alone).
func NewScreen(name string, pad int, color bool, width func() int) *Screen {
	text := layout.Pad("@"+markName(name)+":", pad-1)
	s := &Screen{color: color, width: width, start: true, markW: layout.Width(text) + 1}
	if color {
		s.mark = reset + dim + text + reset + " "
	} else {
		s.mark = reset + text + " "
	}
	screensMu.Lock()
	screens = append(screens, s)
	screensMu.Unlock()
	return s
}

// MarkWidth is how many columns the mark of name takes, before any pad: what a pty's columns
// leave a server's rows.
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

// Writer is the Screen's writer to w, one of the terminal's streams.
func (s *Screen) Writer(w io.Writer) io.Writer { return &screenWriter{s: s, w: w} }

// Flush writes what each writer holds and ends the server's part: its colors reset, the cursor
// shown, the cursor on a row of its own, the Screen no longer one operatorSpeaks resets.
func (s *Screen) Flush() {
	screensMu.Lock()
	for i, o := range screens {
		if o == s {
			screens = append(screens[:i], screens[i+1:]...)
			break
		}
	}
	screensMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.writers {
		if len(w.line)+len(w.carry) > 0 {
			out := s.render("", w.paintLine(w.line, false)) + s.render("", escapeControls(string(w.carry)))
			w.line, w.carry = nil, nil
			_, _ = io.WriteString(w.w, s.unwrapped(out))
		}
		if s.dirty {
			_, _ = io.WriteString(w.w, s.endPart())
			s.dirty = false
		}
	}
}

// endPart is what ends the server's part of the terminal before this devopsy writes: its
// colors reset, the cursor shown, a row of its own; the frontier moved here.
func (s *Screen) endPart() string {
	out := reset + showCursor
	if s.row < s.rows {
		out += fmt.Sprintf("\x1b[%dB\r", s.rows-s.row)
	}
	if s.bottom || s.row == s.rows && !s.start {
		out += "\r\n"
	}
	s.start, s.col, s.row, s.rows, s.sgr, s.bottom = true, 0, 0, 0, "", false
	return out
}

var (
	screensMu sync.Mutex
	screens   []*Screen
)

// operatorSpeaks is what goes before this devopsy writes to w, the terminal (a line, a prompt):
// each live Screen's part there ended (endPart), so no server's colors or hidden cursor reach
// the line, it starts a row of its own below the server's, and no server's move up reaches it
// after. A Screen is there when it writes to w, or both are files (the terminal's streams).
func operatorSpeaks(w io.Writer) string {
	screensMu.Lock()
	defer screensMu.Unlock()
	_, file := w.(*os.File)
	var b strings.Builder
	for _, s := range screens {
		s.mu.Lock()
		there := false
		for _, sw := range s.writers {
			_, f := sw.w.(*os.File)
			there = there || sw.w == w || f && file
		}
		if s.dirty && there {
			b.WriteString(s.endPart())
			s.dirty = false
		}
		s.mu.Unlock()
	}
	return b.String()
}

const (
	autowrapOff = "\x1b[?7l"
	autowrapOn  = "\x1b[?7h"
	showCursor  = "\x1b[?25h"
)

// screenWriter is one stream of a Screen.
type screenWriter struct {
	s *Screen
	w io.Writer
	// line is a row held whole to be painted (Paint, with color: one devopsy or compose
	// paints by its start); carry an escape or a character a write cut.
	line, carry []byte
}

func (w *screenWriter) Write(p []byte) (int, error) {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slicesContains(s.writers, w) {
		s.writers = append(s.writers, w)
	}
	n := len(p)
	data := append(w.carry, p...)
	cut := len(data) - cutTail(data)
	w.carry = append([]byte(nil), data[cut:]...)
	data = data[:cut]
	var out strings.Builder
	for len(data) > 0 {
		i := strings.IndexByte(string(data), '\n')
		if i < 0 {
			w.line = append(w.line, data...)
			break
		}
		line := append(w.line, data[:i+1]...)
		w.line = nil
		data = data[i+1:]
		out.WriteString(s.render("", w.paintLine(line, true)))
	}
	// A partial row goes now, but one with color that a Paint may color whole (devopsy's,
	// compose's): progress, prompts.
	if len(w.line) > 0 && !(s.color && paintable(w.line)) {
		out.WriteString(s.render("", string(w.line)))
		w.line = nil
	}
	if out.Len() > 0 {
		s.dirty = true
		if _, err := io.WriteString(w.w, s.unwrapped(out.String())); err != nil {
			return n, err
		}
	}
	return n, nil
}

// unwrapped is out between autowrap off and on, at a terminal (a width known): the terminal
// never starts a row itself, so a cell the Screen miscounts is clipped, never a row unmarked.
// A Screen with no terminal (a relay's, on a server) writes out alone.
func (s *Screen) unwrapped(out string) string {
	if s.width == nil {
		return out
	}
	return autowrapOff + out + autowrapOn
}

// paintable says whether a partial row may be painted whole once it ends: it starts as a
// devopsy line or a compose step does, and is short.
func paintable(line []byte) bool {
	l := string(line)
	return len(l) <= 4096 && (strings.HasPrefix(l, Prefix) || strings.HasPrefix(l, " ") || strings.HasPrefix(Prefix, l))
}

// paintLine is line (its newline, if any, last) painted with color (Paint), its carriage
// returns kept at the end.
func (w *screenWriter) paintLine(line []byte, newline bool) string {
	text := string(line)
	nl := ""
	if newline && strings.HasSuffix(text, "\n") {
		text, nl = text[:len(text)-1], "\n"
	}
	body := strings.TrimRight(text, "\r")
	if w.s.color {
		body = Paint(body)
	}
	return body + text[len(strings.TrimRight(text, "\r")):] + nl
}

func slicesContains(ws []*screenWriter, w *screenWriter) bool {
	for _, o := range ws {
		if o == w {
			return true
		}
	}
	return false
}

// render is text (pre, then s) as the terminal gets it from the Screen.
func (s *Screen) render(pre, text string) string {
	text = pre + text
	width := 0
	if s.width != nil {
		width = s.width()
	}
	var b strings.Builder
	cell := func(t string, w int) {
		if s.start {
			b.WriteString(s.mark + s.sgr)
			s.col, s.start = s.markW, false
		}
		if width > 0 && s.col+w > width && s.col > s.markW {
			b.WriteString("\r\n" + s.mark + s.sgr)
			s.col = s.markW
			s.down(1)
		}
		b.WriteString(t)
		s.col += w
		if s.row == s.rows {
			s.bottom = true
		}
	}
	escaped := func(t string) {
		for _, r := range t {
			cell(string(r), 1)
		}
	}
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\n':
			b.WriteByte('\n')
			s.start, s.col = true, 0
			s.down(1)
			i++
			continue
		case c == '\r':
			b.WriteByte('\r')
			s.start, s.col = true, 0
			i++
			continue
		case c == '\t':
			for range 8 - s.col%8 {
				cell(" ", 1)
			}
			i++
			continue
		case c == 0x1b:
			n, params, final := csi(text[i:])
			if n == 0 {
				escaped(`\x1b`)
				i++
				continue
			}
			seq := text[i : i+n]
			i += n
			num := 1
			if params != "" && params[0] != '?' {
				if v, err := strconv.Atoi(params); err == nil {
					num = v
				}
			}
			switch {
			case final == 'm':
				if params == "" || params == "0" {
					s.sgr = ""
				} else if len(s.sgr) < 256 {
					s.sgr += seq
				}
				b.WriteString(seq)
			case params == "?25" && (final == 'l' || final == 'h'):
				b.WriteString(seq)
			case final == 'G' && num <= 1:
				b.WriteByte('\r')
				s.start, s.col = true, 0
			case final == 'G', final == 'C', final == 'D':
			case final == 'K' && (params == "1" || params == "2"):
				b.WriteString("\r" + s.mark + s.sgr + "\x1b[K")
				s.start, s.col = false, s.markW
			case final == 'K' && (params == "" || params == "0"):
				b.WriteString(seq)
			case final == 'A' || final == 'B':
				if final == 'A' {
					num = min(max(num, 1), s.row)
				} else {
					num = min(max(num, 1), s.rows-s.row)
				}
				if num == 0 {
					continue
				}
				fmt.Fprintf(&b, "\x1b[%d%c", num, final)
				if final == 'A' {
					s.row -= num
				} else {
					s.row += num
				}
				// The row moved to starts with the mark, whatever it held.
				if !s.start {
					b.WriteString("\r" + s.mark + s.sgr)
					if s.col > s.markW {
						fmt.Fprintf(&b, "\x1b[%dC", s.col-s.markW)
					}
				}
			default:
				escaped(escapeControls(seq))
			}
			continue
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			escaped(fmt.Sprintf(`\x%02x`, c))
		case isControl(r):
			escaped(fmt.Sprintf(`\x%02x`, r))
		case bidi(r):
			escaped(fmt.Sprintf(`\u%04x`, r))
		default:
			cell(text[i:i+n], uniseg.StringWidth(text[i:i+n]))
		}
		i += n
	}
	return b.String()
}

// down moves the Screen's count n rows down.
func (s *Screen) down(n int) {
	s.row += n
	if s.row > s.rows {
		s.rows, s.bottom = s.row, false
	}
}

// bidi says whether r is a bidirectional embedding, override or isolate, which reorders what
// follows it on the row.
func bidi(r rune) bool { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }

// csi is the length of the CSI sequence at s's start (ESC [ params final), its parameters and
// final byte, 0 for none: parameters digits, ';' and '?' alone, a final byte of '@' to '~'.
func csi(s string) (n int, params string, final byte) {
	if !strings.HasPrefix(s, "\x1b[") {
		return 0, "", 0
	}
	i := 2
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ';' || s[i] == '?') {
		i++
	}
	if i == len(s) || s[i] < '@' || s[i] > '~' {
		return 0, "", 0
	}
	return i + 1, s[2:i], s[i]
}
