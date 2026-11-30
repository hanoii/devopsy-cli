package report

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// vt is a terminal as far as the Terminal's tests need one: rows and a cursor, autowrap with its
// pending state, a scrolling screen of a height (moves up and down stop at its edges), wide
// characters, and every cursor-moving sequence honored, so a sequence a writer lets through
// acts. It counts what no writer should let through (harm: strings, resets, saves and restores,
// absolute moves, scrolls, modes but autowrap's) and the relative moves (moves).
type vt struct {
	rows          [][]rune
	top, r, c     int
	width, height int
	wrap, pend    bool
	harm, moves   int
	kinds         map[string]int
	// noDECAWM is a terminal that ignores autowrap's switch.
	noDECAWM bool
	carry    []byte
}

func newVT(w, h int) *vt {
	return &vt{rows: [][]rune{nil}, width: w, height: h, wrap: true, kinds: map[string]int{}}
}

func (t *vt) bad(kind string) { t.harm++; t.kinds[kind]++ }

func (t *vt) Write(p []byte) (int, error) {
	data := append(t.carry, p...)
	t.carry = nil
	s := string(data)
	for i := 0; i < len(s); {
		if s[i] == 0x1b || strings.HasPrefix(s[i:], "\u009b") {
			n := t.escape(s[i:])
			if n == 0 {
				t.carry = []byte(s[i:])
				return len(p), nil
			}
			i += n
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '\n':
			// The tty's own ONLCR, as a cooked terminal has it under ssh -T.
			t.c = 0
			t.lineFeed()
		case r == '\v' || r == '\f':
			t.lineFeed()
		case r == '\r':
			t.c, t.pend = 0, false
		case r == '\b':
			t.c, t.pend = max(0, t.c-1), false
		case r == '\t':
			t.c = min(t.width-1, (t.c/8+1)*8)
		case r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0:
		case unicode.Is(unicode.Cf, r):
		default:
			t.put(r, max(1, uniseg.StringWidth(string(r))))
		}
	}
	return len(p), nil
}

func (t *vt) lineFeed() {
	t.pend = false
	if t.r++; t.r > t.top+t.height-1 {
		t.top++
	}
	for len(t.rows) <= t.r {
		t.rows = append(t.rows, nil)
	}
}

func (t *vt) put(r rune, w int) {
	if t.pend && t.wrap {
		t.lineFeed()
		t.c = 0
	}
	t.pend = false
	if t.c+w > t.width {
		if t.wrap {
			t.lineFeed()
			t.c = 0
		} else {
			t.c = t.width - w
		}
	}
	for len(t.rows[t.r]) < t.c+w {
		t.rows[t.r] = append(t.rows[t.r], ' ')
	}
	t.rows[t.r][t.c] = r
	for k := 1; k < w; k++ {
		t.rows[t.r][t.c+k] = 0
	}
	if t.c+w >= t.width {
		t.c = t.width - 1
		t.pend = t.wrap
	} else {
		t.c += w
	}
}

// escape acts on the sequence at s's start and returns its length, 0 when it is cut.
func (t *vt) escape(s string) int {
	i := 1
	csi := false
	switch {
	case strings.HasPrefix(s, "\u009b"):
		i, csi = len("\u009b"), true
	case len(s) < 2:
		return 0
	case s[1] == '[':
		i, csi = 2, true
	case s[1] == ']' || s[1] == 'P' || s[1] == '_' || s[1] == '^':
		// OSC, DCS, APC, PM: to BEL or ST.
		for j := 2; j < len(s); j++ {
			if s[j] == 0x07 || s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				t.bad("string " + s[1:2])
				if s[j] == 0x07 {
					return j + 1
				}
				return j + 2
			}
		}
		return 0
	default:
		switch s[1] {
		case 'c', '7', '8':
			t.bad("ESC " + s[1:2])
		case 'M':
			t.bad("ESC M")
			t.r = max(t.top, t.r-1)
		case 'D', 'E':
			t.bad("ESC " + s[1:2])
			t.lineFeed()
		}
		return 2
	}
	if !csi {
		return 2
	}
	j := i
	for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';' || s[j] == '?' || s[j] == ':') {
		j++
	}
	for j < len(s) && s[j] >= ' ' && s[j] <= '/' {
		j++
	}
	if j == len(s) {
		return 0
	}
	params, final := s[i:j], s[j]
	n, _ := strconv.Atoi(strings.SplitN(params, ";", 2)[0])
	one := max(n, 1)
	bottom := t.top + t.height - 1
	grow := func() {
		for len(t.rows) <= t.r {
			t.rows = append(t.rows, nil)
		}
	}
	switch final {
	case 'm':
		if strings.Contains(params, "?") {
			t.bad("CSI ?m")
		}
	case 'h', 'l':
		switch params {
		case "?7":
			t.wrap = final == 'h' || t.noDECAWM
			t.pend = t.pend && t.wrap
		default:
			t.bad("CSI mode " + params)
		}
	case 'A', 'F':
		t.moves++
		t.r, t.pend = max(t.top, t.r-one), false
		if final == 'F' {
			t.c = 0
		}
	case 'B', 'E':
		t.moves++
		t.r, t.pend = min(bottom, t.r+one), false
		grow()
		if final == 'E' {
			t.c = 0
		}
	case 'C':
		t.moves++
		t.c, t.pend = min(t.width-1, t.c+one), false
	case 'D':
		t.moves++
		t.c, t.pend = max(0, t.c-one), false
	case 'G':
		t.moves++
		t.c, t.pend = min(t.width-1, one-1), false
	case 'H', 'f', 'd':
		t.bad("CSI absolute move")
		t.r, t.pend = min(bottom, t.top+one-1), false
		grow()
		if final != 'd' {
			t.c = 0
		}
	case 'J':
		t.bad("CSI J")
		for r := t.r + 1; r < len(t.rows); r++ {
			t.rows[r] = nil
		}
	case 'K':
		row := t.rows[t.r]
		switch n {
		case 0:
			if t.c < len(row) {
				t.rows[t.r] = row[:t.c]
			}
		case 1:
			for k := 0; k <= t.c && k < len(row); k++ {
				row[k] = ' '
			}
		case 2:
			t.rows[t.r] = nil
		}
	default:
		t.bad("CSI " + string(final))
	}
	return j + 1
}

// resize sets the terminal's size as a terminal that keeps its bottom rows does.
func (t *vt) resize(w, h int) {
	t.width, t.height = w, h
	t.top = max(0, max(t.top, t.r-h+1))
	if t.c >= w {
		t.c = w - 1
	}
	t.pend = false
}

// shown is every row, the ones scrolled off first, trailing blanks cut.
func (t *vt) shown() []string {
	var out []string
	for _, row := range t.rows {
		out = append(out, strings.TrimRight(strings.ReplaceAll(string(row), "\x00", ""), " "))
	}
	return out
}
