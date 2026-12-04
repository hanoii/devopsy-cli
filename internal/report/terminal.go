package report

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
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
	if !utf8Locale() {
		// A terminal outside a UTF-8 locale reads a character's bytes from 0x80 as controls.
		text = escapeHigh(text)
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

// MarkNamesApart is a and b as their marks name them where markName would name both alike (two
// hosts of one domain, cut alike): both from the same byte before the first one they differ in,
// cut there with a '~', so a sync's two servers never share a mark.
func MarkNamesApart(a, b string) (string, string) {
	if a == b || markName(a) != markName(b) {
		return a, b
	}
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	start := max(0, i-maxMark/2)
	if start == 0 {
		return a, b
	}
	return "~" + a[start:], "~" + b[start:]
}

// A Stream is one stream of a server's session on a Terminal (its stdout, its stderr): every row
// it writes starts with "@<name>: ", including the rows it breaks itself at the terminal's width,
// with autowrap off around each write, so the terminal never starts a row unmarked. Its colors
// pass with the operator's (an allow list, sgrAllowed), each row ending with them reset; a
// carriage return, a move to the first column and a line's erasing start its own row again,
// erased, with that row's next cell, so the cursor never rests at the start of a row of a
// server's; every other control character, a bidi control, any other sequence, and at a terminal
// that is not in UTF-8 every byte from 0x80 up, show escaped (\x1b, as Copyable shows them).
type Stream struct {
	t     *Terminal
	w     io.Writer
	color bool
	// utf8 says the terminal reads UTF-8 (utf8Locale).
	utf8  bool
	width func() int
	mark  string
	markW int
	// markText is the plain mark's text, unpadded ("@<name>:").
	markText string
	// own and more are the marks of a line the server's devopsy proved (Proven), on its first
	// row and on the rows a line too wide goes on to; ownRelay and moreRelay the same for one
	// the relay passed on from another server's devopsy (Relayed), after them.
	own, more, ownRelay, moreRelay string
	// relay is the mark a relay on the server gives the rows of another server's it passes on
	// (RelayMark, a sync's child on the push's stream), repeated on each row such a row goes on
	// to; relayed says the row is one.
	relay   []byte
	relayed bool
	// line is a row held whole to be painted (Paint, with color: one devopsy or compose paints
	// by its start); carry an escape or a character a write cut.
	line, carry []byte
	// inRow: the server's row has cells since its start; col is their columns, head its first
	// bytes (as many as relay has); restart says the row starts again, erased, at its next cell.
	inRow   bool
	col     int
	head    []byte
	restart bool
	// sgr is the colors the server set on its row since their last reset, written again after
	// each mark the row goes on to; relaySgr the same for a relayed row, another server's: each
	// author's rows keep their own, and both end with the row (a newline, a restart). owed says
	// the row's colors are not written yet: its head may still be the relay's mark, which shows
	// in no server's colors.
	sgr, relaySgr string
	owed          bool
	// fresh: nothing of this write was shown yet, so its first cell never continues a row on
	// trust (the terminal's echo of the operator's typing may have moved the cursor).
	fresh bool
	// held counts the unended tails of large writes held back (heldTail), so a pause's release
	// shows only the one it was armed for.
	held int
}

// Stream is the stream of the server named name writing to w, its rows marked "@<name>: "
// (markName) padded to pad columns (a sync's two servers' marks alike), dim with color, which
// also paints its lines (Paint) and lets a server's colors through; width is the terminal's
// columns, read at each write (0 for unknown: no row broken).
func (t *Terminal) Stream(w io.Writer, name string, pad int, color bool, width func() int) *Stream {
	s := &Stream{t: t, w: w, color: color, utf8: utf8Locale(), width: width, markText: "@" + markName(name) + ":"}
	s.own, s.more = ownMarks(name, pad)
	s.padMark(pad)
	terminalsMu.Lock()
	t.ws = append(t.ws, w)
	terminalsMu.Unlock()
	return s
}

// padMark makes the stream's plain mark, its text padded to pad columns.
func (s *Stream) padMark(pad int) {
	text := layout.Pad(s.markText, pad-1)
	s.markW = layout.Width(text) + 1
	if s.color {
		s.mark = reset + dim + text + reset + " "
	} else {
		s.mark = reset + text + " "
	}
}

// AlignOwn pads the stream's plain mark to its own mark's width ("devopsy@<name>: "), so the rows
// of both start their text in one column: --log's rows, each starting with its time.
func (s *Stream) AlignOwn() *Stream {
	s.padMark(layout.Width(s.own))
	return s
}

// Relays says the stream's server passes on another's rows through a relay of that name
// (Relay): a row starting with its mark keeps it on every row the stream goes on to.
func (s *Stream) Relays(name string) *Stream {
	s.relay = []byte(RelayMark(name))
	s.ownRelay, s.moreRelay = ownMarks(name, 0)
	return s
}

// ownMarks are the marks of a line the devopsy of the server named name proved, padded to pad
// columns past the word devopsy (a sync's two servers' alike): "devopsy@<name>: " on its first
// row, "devopsy@<name>+ " on the rows a line too wide goes on to.
func ownMarks(name string, pad int) (own, more string) {
	at := ownWord + "@" + markName(name)
	return layout.Pad(at+":", pad-1+len(ownWord)) + " ", layout.Pad(at+"+", pad-1+len(ownWord)) + " "
}

// ownWord starts the mark of a line a server's devopsy proved.
const ownWord = "devopsy"

// Proven shows line, one the server's devopsy proved (ProofReader), as rows of its own: the row
// open ended first, whoever's, then the second mark, "devopsy@<name>: ", in place of the line's
// own Prefix, the line painted as devopsy's (PaintOwn) and escaped whole, no color of the
// server's passing. A line too wide goes on under "devopsy@<name>+ ", never its first mark: the
// words devopsy quotes may start that row. Nothing continues its last row.
func (s *Stream) Proven(line string) { s.proven(s.own, s.more, line) }

// Relayed shows line, one the relay's server's devopsy proved and the stream's server's devopsy
// passed on (its text the relay's mark, RelayMark, then the line), as Proven does under both
// devopsy's marks: "devopsy@vm1: devopsy@vm2:dev: ". One whose mark is not the stream's relay's
// shows as the stream's server's own (Proven): that server's devopsy wrote it.
func (s *Stream) Relayed(line string) {
	if s.relay == nil || !strings.HasPrefix(line, string(s.relay)) {
		s.Proven(line)
		return
	}
	s.proven(s.own+s.ownRelay, s.more+s.moreRelay, line[len(s.relay):])
}

// proven writes line's rows under first and more, with t's lock taken.
func (s *Stream) proven(first, more, line string) {
	t := s.t
	t.mu.Lock()
	defer t.mu.Unlock()
	var b strings.Builder
	// The server's bytes held back came before the line: they go first, a character or an
	// escape a write cut escaped as at the stream's end (Flush), and a pause's release lets go
	// of none.
	if len(s.line)+len(s.carry) > 0 {
		s.fresh = true
		b.WriteString(s.render(string(s.line)) + s.render(escapeIn(string(s.carry), s.utf8)))
		s.line, s.carry = nil, nil
	}
	s.held++
	switch {
	case t.open != nil || t.operator:
		b.WriteString(s.endRow())
	case t.colored:
		b.WriteString(reset)
		t.colored = false
	}
	t.operator = false
	width := 0
	if s.width != nil {
		width = s.width()
	}
	runs := []run{{"", escapeIn(line, s.utf8)}}
	if s.color {
		runs = ownRuns(runs[0].text)
	}
	runs[0].text = strings.TrimPrefix(runs[0].text, Prefix)
	head := runs[0].style
	col, styled := 0, ""
	style := func(st string) {
		if st == styled {
			return
		}
		if styled != "" {
			b.WriteString(reset)
		}
		b.WriteString(st)
		styled = st
	}
	row := func(mark string) {
		if width > 0 && len(mark) >= width {
			// No column left for the line: the mark cut, as the relay's is (render).
			mark = mark[:max(1, width-1)]
		}
		b.WriteString("\r")
		style(head)
		b.WriteString(mark)
		col = len(mark)
	}
	row(first)
	markW := col
	for _, r := range runs {
		style(r.style)
		for _, c := range r.text {
			cs, w := string(c), uniseg.StringWidth(string(c))
			if c == '\t' {
				// To the next stop counted from the mark, as a server's row (render).
				n := 8 - (col-markW)%8
				cs, w = strings.Repeat(" ", n), n
			}
			if width > 0 && col > markW && col+w > width {
				style("")
				b.WriteString("\r\n")
				row(more)
				style(r.style)
				if c == '\t' {
					continue
				}
			}
			b.WriteString(cs)
			col += w
		}
	}
	style("")
	b.WriteString("\r\n")
	t.open = nil
	_, _ = io.WriteString(s.w, autowrapOff+b.String()+autowrapOn)
}

const (
	autowrapOff = "\x1b[?7l"
	autowrapOn  = "\x1b[?7h"
	eraseRight  = "\x1b[K"
	// maxChunk is about the most a stream writes to the terminal at once, each part between
	// autowrap off and on: a devopsy killed or stopped mid-write leaves autowrap off only within
	// one part's write.
	maxChunk = 32 << 10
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
	var err error
	emit := func() {
		if out.Len() > 0 && err == nil {
			_, err = io.WriteString(s.w, autowrapOff+out.String()+autowrapOn)
		}
		out.Reset()
	}
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			s.line = append(s.line, data...)
			break
		}
		line := data[:i+1]
		if len(s.line) > 0 {
			line = append(s.line, line...)
		}
		s.line = nil
		data = data[i+1:]
		out.WriteString(s.render(s.paintLine(line, true)))
		if out.Len() >= maxChunk {
			emit()
		}
	}
	// A partial row goes now, but one with color that a Paint may color whole (devopsy's,
	// compose's), and the unended tail of a large write, which a read cut where a buffer ended:
	// it waits for the next write, or a pause (heldTail), so a whole line never shows as two
	// rows.
	s.held++
	switch {
	case len(s.line) == 0, s.color && paintable(s.line):
	case n >= largeWrite:
		gen := s.held
		time.AfterFunc(heldTail, func() { s.release(gen) })
	default:
		out.WriteString(s.render(string(s.line)))
		s.line = nil
	}
	emit()
	return n, err
}

const (
	// largeWrite is the size from which a write's unended tail is taken for one a read cut.
	largeWrite = 4096
	// heldTail is the longest such a tail waits for the rest of its line.
	heldTail = 200 * time.Millisecond
)

// release shows the tail a large write held (Write), unless a write came since.
func (s *Stream) release(gen int) {
	t := s.t
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.held != gen || len(s.line) == 0 {
		return
	}
	s.fresh = true
	out := s.render(string(s.line))
	s.line = nil
	if out != "" {
		_, _ = io.WriteString(s.w, autowrapOff+out+autowrapOn)
	}
}

// Flush writes what the stream holds and ends its row, its colors reset, and lets go of its
// writer: what the operator writes next starts a row of its own.
func (s *Stream) Flush() {
	t := s.t
	t.mu.Lock()
	defer t.mu.Unlock()
	out := ""
	s.fresh = true
	if len(s.line)+len(s.carry) > 0 {
		out = s.render(s.paintLine(s.line, false)) + s.render(escapeIn(string(s.carry), s.utf8))
		s.line, s.carry = nil, nil
	}
	switch {
	case t.open == s:
		out += s.endRow()
	case t.open == nil && t.colored:
		out += reset
		t.colored = false
	}
	s.inRow, s.col, s.head, s.restart, s.relayed = false, 0, nil, false, false
	s.sgr, s.relaySgr, s.owed = "", "", false
	if out != "" {
		_, _ = io.WriteString(s.w, autowrapOff+out+autowrapOn)
	}
	terminalsMu.Lock()
	if i := slices.Index(t.ws, s.w); i >= 0 {
		t.ws = slices.Delete(t.ws, i, i+1)
	}
	terminalsMu.Unlock()
}

// endRow ends the row the cursor is in, its colors reset first, with t's lock held.
func (s *Stream) endRow() string {
	t := s.t
	out := "\r\n"
	if t.colored {
		out = reset + out
		t.colored = false
	}
	t.open = nil
	return out
}

// paintable says whether a partial row may be painted whole once it ends (PaintOther): it starts
// as a compose step does, and is short.
func paintable(line []byte) bool {
	return len(line) <= 4096 && line[0] == ' '
}

// paintLine is line (its newline, if any, last) painted with color as a row no proof made
// devopsy's (PaintOther), its carriage returns kept at the end.
func (s *Stream) paintLine(line []byte, newline bool) string {
	text := string(line)
	nl := ""
	if newline && strings.HasSuffix(text, "\n") {
		text, nl = text[:len(text)-1], "\n"
	}
	body := strings.TrimRight(text, "\r")
	if s.color {
		body = PaintOther(body)
	}
	return body + text[len(strings.TrimRight(text, "\r")):] + nl
}

// render is text as the terminal gets it from the stream, with t's lock held.
func (s *Stream) render(text string) string {
	t := s.t
	width := 0
	if s.width != nil {
		width = s.width()
	}
	var b strings.Builder
	// newRow starts a row of the server's: whoever's row the cursor is in ended, the mark from
	// the row's first column, and a row continued, a relayed one's relay mark cut to fit, then
	// its author's colors; a new row's colors wait for its head (owe).
	newRow := func(continued bool) {
		if t.open != nil || t.operator {
			b.WriteString(s.endRow())
		}
		t.open, t.operator = s, false
		b.WriteString("\r" + s.mark)
		s.col = 0
		if !continued {
			s.head, s.relayed = nil, false
			s.owe(&b)
			return
		}
		if s.relayed {
			m := s.relay
			if width > 0 {
				m = m[:max(1, min(len(m), width-s.markW-1))]
			}
			b.Write(m)
			s.col = len(m)
		}
		s.colors(&b)
	}
	cell := func(c string, w int) {
		switch {
		case s.restart && t.open == s:
			b.WriteString("\r" + s.mark + eraseRight)
			t.colored = false
			s.col, s.head, s.relayed = 0, nil, false
			s.owe(&b)
		case s.restart, t.open != s, s.fresh:
			// A row continued after another's turn, or in a later write, starts a new row.
			newRow(s.inRow && !s.restart)
		}
		s.restart, s.fresh = false, false
		// A row is relayed on the relay's whole mark at its head; while its head is still that
		// mark's start, nothing breaks it (autowrap off clips at the edge) and its colors wait.
		inMark := false
		if len(s.head) < len(s.relay) {
			s.head = append(s.head, c...)
			inMark = bytes.HasPrefix(s.relay, s.head)
			s.relayed = len(s.head) >= len(s.relay) && bytes.HasPrefix(s.head, s.relay)
		}
		if width > 0 && s.col > 0 && s.markW+s.col+w > width && !inMark {
			b.WriteString(s.endRow())
			newRow(true)
		}
		if s.owed && !inMark {
			s.colors(&b)
		}
		b.WriteString(c)
		s.col += w
		s.inRow = true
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
				b.WriteString(s.endRow())
			case !s.inRow:
				// An empty row is marked too.
				newRow(false)
				b.WriteString(s.endRow())
			}
			s.inRow, s.col, s.head, s.restart, s.relayed = false, 0, nil, false, false
			s.sgr, s.relaySgr, s.owed = "", "", false
			i++
			continue
		case c == '\r':
			s.restartRow()
			i++
			continue
		case c == '\t':
			// To the next stop counted from the mark, once the row is placed: as many spaces as
			// that takes from where the tab starts, none past a row's break.
			cell(" ", 1)
			for k := (8 - s.col%8) % 8; k > 0 && (width == 0 || s.markW+s.col+1 <= width); k-- {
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
			case final == 'm' && sgrAllowed(params) && n <= 64:
				if !s.color {
					// No colors of a server's where the operator's are off (NO_COLOR).
					break
				}
				seq := text[i : i+n]
				state := s.author()
				switch {
				case params == "" || params == "0":
					*state = ""
				case strings.HasPrefix(params, "0;") || len(*state) >= 256:
					*state = seq
				default:
					*state += seq
				}
				// Written now on the server's own row once its head is decided, else after its
				// next mark.
				if t.open == s && !s.restart && !s.owed {
					b.WriteString(seq)
					t.colored = *state != ""
				}
			case final == 'K' && (params == "1" || params == "2"), final == 'G' && (params == "" || params == "1"):
				s.restartRow()
			case final == 'K' && (params == "" || params == "0"):
			default:
				cells(escapeIn(text[i:i+n], s.utf8))
			}
			i += n
			continue
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		if e := escapeRune(r, text[i:i+n], s.utf8); e != "" {
			cells(e)
		} else {
			cell(text[i:i+n], uniseg.StringWidth(text[i:i+n]))
		}
		i += n
	}
	return b.String()
}

// restartRow says the server's row starts again, erased, at its next cell, its colors ended.
func (s *Stream) restartRow() {
	if s.inRow {
		s.restart = true
		s.sgr, s.relaySgr = "", ""
	}
}

// author is the color state of the row's author: the relay's for a relayed row, else the server's.
func (s *Stream) author() *string {
	if s.relayed {
		return &s.relaySgr
	}
	return &s.sgr
}

// owe leaves the row's colors for its first cell past the relay's mark, with a relay; without
// one they go now.
func (s *Stream) owe(b *strings.Builder) {
	if s.relay == nil {
		s.colors(b)
		return
	}
	s.owed = true
}

// colors writes the colors of the row's author, with t's lock held.
func (s *Stream) colors(b *strings.Builder) {
	sgr := *s.author()
	b.WriteString(sgr)
	s.t.colored = s.t.colored || sgr != ""
	s.owed = false
}

// sgrAllowed says whether a color sequence's parameters are colors and plain attributes alone:
// a reset, bold, dim, italic, underline, blink, reverse, conceal, strike and their ends, the
// colors of the text and the background (named, bright, 256 and RGB), never a font (10 to 20)
// nor a parameter a terminal may read as anything else.
func sgrAllowed(params string) bool {
	if params == "" {
		return true
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		if ext, rest, ok := strings.Cut(p, ":"); ok {
			// 38:5:n, 38:2::r:g:b and the like, for the text, the background and the underline.
			if ext != "38" && ext != "48" && ext != "58" || strings.Trim(rest, "0123456789:") != "" {
				return false
			}
			continue
		}
		v, err := strconv.Atoi(p)
		switch {
		case p == "":
			v = 0
		case err != nil:
			return false
		}
		switch {
		case v <= 9, v >= 21 && v <= 29, v >= 30 && v <= 37, v == 39, v >= 40 && v <= 47, v == 49,
			v >= 90 && v <= 97, v >= 100 && v <= 107:
		case v == 38 || v == 48:
			// 5;n or 2;r;g;b.
			switch {
			case i+2 < len(parts) && parts[i+1] == "5":
				i += 2
			case i+4 < len(parts) && parts[i+1] == "2":
				i += 4
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

// utf8Locale says whether the locale (LC_ALL, else LC_CTYPE, else LANG) reads UTF-8: a terminal
// that does not takes the bytes 0x80 to 0x9f, a character's included, for controls.
func utf8Locale() bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := strings.ToLower(os.Getenv(k)); v != "" {
			return strings.Contains(v, "utf-8") || strings.Contains(v, "utf8")
		}
	}
	return false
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

// RelayMark is the mark a relay of the server named name gives each row it passes on (Relay),
// which the operator's stream of the relaying server keeps on every row such a row goes on to
// (Stream.Relays).
func RelayMark(name string) string { return "@" + markName(name) + ": " }

// A Relay is a server's stream w shared by another server's rows it passes on (Write, each row
// marked RelayMark: a sync's push on the parent's server, the child's) and its own bytes (Own),
// a line prefixer that keeps no state but whose row is unended: a mark before a passed-on row's
// first byte, after a newline, a carriage return, a move to the first column or a line's erasing
// (what a Stream takes for a row's start), and either side's unended row ended with a newline
// before the other writes, as speak ends a server's before the operator's line. What it passes
// on is escaped where it is shown (a Stream on the operator's terminal), never here, and
// nothing of its own but the marks and those newlines is written, so a row the child wrote reads
// @<parent>: @<child>: on the operator's terminal, never as the parent's own.
type Relay struct {
	mu   sync.Mutex
	w    io.Writer
	mark string
	// start: a passed-on row has not started, its mark owed; open says the server's own row
	// is unended.
	start, open bool
	carry       []byte
}

// NewRelay is the relay of the server named name's rows onto w.
func NewRelay(w io.Writer, name string) *Relay {
	return &Relay{w: w, mark: RelayMark(name), start: true}
}

// Write passes on the other server's bytes, every row marked.
func (r *Relay) Write(p []byte) (int, error) {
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
			if r.open {
				b.WriteByte('\n')
				r.open = false
			}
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

// Mark is the mark r gives each row it passes on (RelayMark), which a line it passes on proven
// starts with too (Sink.Relayed).
func (r *Relay) Mark() string { return r.mark }

// Own is the writer of the relaying server's own bytes onto w: a passed-on row left unended is
// ended first.
func (r *Relay) Own() io.Writer { return relayOwn{r, r.w} }

// OwnTo is Own onto to, a writer of the same stream as the relay's (the session alone, where the
// relay's writer also copies to a file): the relaying server's proven lines, which no file but the
// session's reader may get.
func (r *Relay) OwnTo(to io.Writer) io.Writer { return relayOwn{r, to} }

type relayOwn struct {
	r  *Relay
	to io.Writer
}

func (o relayOwn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	err := o.r.own(p[len(p)-1] != '\n', func(pre string) error {
		_, err := io.WriteString(o.to, pre+string(p))
		return err
	})
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// OwnLine runs write, a whole line of the relaying server's own going to more than one writer
// (the session framed, a file plain), under r's lock with what ends the passed-on row r left
// open ("\n", else ""): the row ends in each, and no byte the relay passes on comes between.
func (r *Relay) OwnLine(write func(pre string)) {
	_ = r.own(false, func(pre string) error {
		write(pre)
		return nil
	})
}

// own is every write of the relaying server's own: write, under r's lock, given what ends the
// passed-on row left open; open says the write leaves the server's own row unended.
func (r *Relay) own(open bool, write func(pre string) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	pre := ""
	if !r.start {
		pre, r.start = "\n", true
	}
	r.open = open
	return write(pre)
}

// TerminalMode is a terminal's mode (its echo, its line editing) as it was when saved, for
// whoever kills a process that changed it (a prompt with its echo off) to put it back: a
// process killed outright puts back nothing.
type TerminalMode struct {
	fd    int
	state *term.State
}

// SaveTerminalMode is fd's terminal's mode now, an error when fd is no terminal.
func SaveTerminalMode(fd int) (*TerminalMode, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	return &TerminalMode{fd, state}, nil
}

// Restore puts the saved mode back when it changed since and devopsy is the terminal's
// foreground, and says whether it did. In the background a process of devopsy's could not
// have changed it (a prompt there stops on SIGTTIN): the foreground program did, and a write
// would stop devopsy (SIGTTOU) to put a stale mode under it.
func (m *TerminalMode) Restore() bool {
	if now, err := term.GetState(m.fd); err == nil && *now == *m.state {
		return false
	}
	if fg, err := unix.IoctlGetInt(m.fd, unix.TIOCGPGRP); err != nil || fg != unix.Getpgrp() {
		return false
	}
	return term.Restore(m.fd, m.state) == nil
}
