// Package report is how devopsy talks: every line it says, on stderr,
// starts with "devopsy: ", so it stands apart from what Compose, Docker
// and a project's steps print around it, and says its level after it:
//
//	devopsy: releasing 20261019214911 to vm1:prod
//	devopsy: warning: vm1 keeps traefik/.env
//	devopsy: error: the parent @vm1:prod has no current release
//	devopsy: | a sync copies from a released parent
//	devopsy: | to fix it:
//	devopsy: | $ devopsy @vm1:prod --release
//
// Info has no tag; details and fixes follow on "| " lines, commands to
// copy after "$ ". Each line says what it is by itself, so coloring
// (Paint, Session), logs and grep never need the line before. Callers
// give the words (lowercase, no final period); this package adds
// everything else: the prefix, the tag, the bars, the numbering, the
// color and the verbosity filter. Results (help, lists, --env, data) go
// to stdout and never through here.
//
// Rules: the Output conventions in AGENTS.md.
package report

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// Level is how much a line matters: what Paint colors it, and whether
// the verbosity shows it.
type Level int

const (
	// TraceLevel lines show with -vv: scripts devopsy runs.
	TraceLevel Level = iota
	// DebugLevel lines show with -v: what devopsy runs.
	DebugLevel
	// InfoLevel is progress, and what a command did.
	InfoLevel
	// WarnLevel: the command goes on, something needs attention.
	WarnLevel
	// ErrorLevel: the command fails. The last error is its exit code's
	// reason; whatever goes on is a warning.
	ErrorLevel
)

// Prefix starts every line devopsy says.
const Prefix = "devopsy: "

// BarMark starts a line that continues the one before, after the
// Prefix: details and fixes.
const BarMark = "| "

// Bar starts a line that continues the one before: details and fixes.
const Bar = Prefix + BarMark

// cmdMark starts a command to copy: only this package writes it
// (TestNothingSaysAround), so every command is laid out one way.
const cmdMark = "$ "

// SplitCmd splits a line of RemedyLines that is a command into what
// leads it (a number, an indent) and the command shown after "$ ", for
// painting it apart; ok false for any other line.
func SplitCmd(line string) (lead, cmd string, ok bool) {
	cmd = strings.TrimLeft(line, " 0123456789.")
	if !strings.HasPrefix(cmd, cmdMark) {
		return "", "", false
	}
	return line[:len(line)-len(cmd)], cmd, true
}

var tags = map[Level]string{TraceLevel: "trace", DebugLevel: "debug", WarnLevel: "warning", ErrorLevel: "error"}

// Tag is the level's word after the prefix: "" for info.
func (l Level) Tag() string { return tags[l] }

// Mark is what a line of level l says after the prefix: "<tag>: ", ""
// for info.
func (l Level) Mark() string {
	if t := l.Tag(); t != "" {
		return t + ": "
	}
	return ""
}

// Head is what a line of level l starts with: "devopsy: " for info,
// "devopsy: <tag>: " otherwise.
func Head(l Level) string { return Prefix + l.Mark() }

// Line is msg as one line of level l. A newline in msg is the caller's
// mistake; Lines splits them.
func Line(l Level, msg string) string { return Head(l) + msg }

// Example is an example in the words of a fix that edits what was typed ("(@vm1:prod, say)"),
// one form for every one: a command devopsy offers whole takes a placeholder instead (Offer).
func Example(ex string) string { return "(" + ex + ", say)" }

// Remedy is what a line offers to do: a fix, a way out of what is wrong
// (Fix), or a hint, a command worth knowing (Hint); text says what it
// does, the commands do it.
type Remedy struct {
	Text string   `json:"text,omitempty"`
	Cmds []string `json:"commands,omitempty"`
	// Hint is a hint's: shown in order, never under "to fix it:".
	Hint bool `json:"hint,omitempty"`
}

// Fix is a way out of what a line says is wrong: text says what to do
// (it may be empty when the commands say it all), cmds are shown after
// "$ ", to copy. A line's fixes are alternatives (RemedyLines).
func Fix(text string, cmds ...string) Remedy { return Remedy{Text: text, Cmds: cmds} }

// Hint is a command worth knowing, said after a line's details and its
// fixes: text (perhaps empty), then cmds after "$ ". A line's hints are
// steps, in order (RemedyLines).
func Hint(text string, cmds ...string) Remedy { return Remedy{Text: text, Cmds: cmds, Hint: true} }

// RemedyLines lays out rs, without a bar (a string of several lines
// stays one), an empty one skipped: the fixes first, one under "to fix
// it:", more under "to fix it, do one of these:", each numbered, a text
// of several lines under its number; then each hint's text and its
// commands, in order. A fix is the way out of what the line says, so it
// comes first wherever a caller puts it among the hints.
func RemedyLines(rs []Remedy) []string {
	out, _ := remedyLines(rs)
	return out
}

// Row is a line of Rows: its text (Copyable), whether it goes after a
// bar (BarMark), and Hang, the column in its text where a part of it
// cut to fit a width goes on (under a numbered fix's text, its number's
// width).
type Row struct {
	Text string
	Bar  bool
	Hang int
}

// Rows lay out msg at level l as Lines does, without the Prefix: msg's
// first line after l's Mark, then msg's other lines, the details and
// the remedies (RemedyLines), each after a bar (every string split at
// its newlines). A report laid out apart from Lines (a table of
// entries) shows a message by them.
func Rows(l Level, msg string, details []string, remedies []Remedy) []Row {
	head, rest, _ := strings.Cut(strings.TrimRight(msg, "\n"), "\n")
	out := []Row{{Text: l.Mark() + Copyable(head)}}
	add := func(s string, hang int) {
		for _, x := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
			out = append(out, Row{Text: strings.TrimRight(Copyable(x), " "), Bar: true, Hang: hang})
		}
	}
	if rest != "" {
		add(notCmd(rest), 0)
	}
	for _, d := range details {
		add(notCmd(d), 0)
	}
	lines, hangs := remedyLines(remedies)
	for i, r := range lines {
		add(r, hangs[i])
	}
	return out
}

// remedyLines is RemedyLines' layout, with each string's hang.
func remedyLines(rs []Remedy) (out []string, hangs []int) {
	add := func(hang int, s string) {
		out = append(out, s)
		hangs = append(hangs, hang)
	}
	var fixes, hints []Remedy
	for _, r := range rs {
		switch {
		case r.Text == "" && len(r.Cmds) == 0:
			// nothing to say (a bare --fix)
		case r.Hint:
			hints = append(hints, r)
		default:
			fixes = append(fixes, r)
		}
	}
	switch len(fixes) {
	case 0:
	case 1:
		add(0, "to fix it:")
		if fixes[0].Text != "" {
			add(0, notCmd(fixes[0].Text))
		}
		for _, c := range fixes[0].Cmds {
			add(0, cmdMark+c)
		}
	default:
		add(0, "to fix it, do one of these:")
		for i, f := range fixes {
			num := fmt.Sprintf("%d. ", i+1)
			indent := strings.Repeat(" ", len(num))
			cmds := f.Cmds
			if f.Text != "" {
				add(len(num), num+strings.ReplaceAll(strings.TrimRight(notCmd(f.Text), "\n"), "\n", "\n"+indent))
			} else if len(cmds) > 0 {
				add(len(num), num+cmdMark+cmds[0])
				cmds = cmds[1:]
			}
			for _, c := range cmds {
				add(len(num), indent+cmdMark+c)
			}
		}
	}
	for _, h := range hints {
		if h.Text != "" {
			add(0, notCmd(h.Text))
		}
		for _, c := range h.Cmds {
			add(0, cmdMark+c)
		}
	}
	return out, hangs
}

// notCmd is s with each of its lines that starts as a command offered does (SplitCmd), or reads
// so at a terminal behind a blank or a character that shows as nothing (a tab, a no-break space, a
// zero-width space or another of Unicode's format characters), written so it does not, its "$ " as
// "\$ ": a detail or a remedy's text holds words (a server's, a tool's), and only a remedy's
// commands are offered to copy.
func notCmd(s string) string {
	if !strings.Contains(s, cmdMark) {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		cmd := strings.TrimLeftFunc(l, func(r rune) bool {
			return strings.ContainsRune(" 0123456789.", r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
		})
		if strings.HasPrefix(cmd, cmdMark) {
			lines[i] = l[:len(l)-len(cmd)] + `\` + cmd
		}
	}
	return strings.Join(lines, "\n")
}

// Lines formats msg at level l: msg's first line after Head(l), then
// msg's other lines, the details and the remedies (RemedyLines), each on
// a Bar line (every string split at its newlines).
func Lines(l Level, msg string, details []string, remedies []Remedy) []string {
	var out []string
	for _, r := range Rows(l, msg, details, remedies) {
		line := Prefix + r.Text
		if r.Bar {
			line = strings.TrimRight(Bar+r.Text, " ")
		}
		out = append(out, line)
	}
	return out
}

// Copyable quotes each address in line holding an IPv6 address in
// brackets (@'[2001:db8::1]:22:prod', a server with a port), which zsh
// would take for a glob and refuse, so a command devopsy names copies as
// shown, wherever it is in the line. An address already in quotes (a
// word holding one, or between words opening and closing them) stays as
// it is, and so do the punctuation after it and brackets of another kind
// (a placeholder, @[<server>:]<env>). A control character (a tab aside)
// shows escaped, \x1b, never sent: a name another user chose (a project
// user's directory or link, which --server-info shows an admin) would
// otherwise move the cursor, rewrite what the line says, or reach the
// terminal's own commands.
func Copyable(line string) string {
	line = escapeControls(line)
	words := strings.Split(line, " ")
	quoted := false
	for i, w := range words {
		if !quoted && strings.HasPrefix(w, "@") && bracketsIPv6(w) && !strings.ContainsAny(w, `'"`) {
			addr := strings.TrimRight(w, ",;.)")
			words[i] = "@'" + addr[1:] + "'" + w[len(addr):]
		}
		if strings.HasPrefix(strings.TrimLeft(w, "("), "'") {
			quoted = true
		}
		if strings.HasSuffix(strings.TrimRight(w, ",;.)"), "'") {
			quoted = false
		}
	}
	return strings.Join(words, " ")
}

func bracketsIPv6(w string) bool {
	_, after, ok := strings.Cut(w, "[")
	inner, _, closed := strings.Cut(after, "]")
	a, err := netip.ParseAddr(inner)
	return ok && closed && err == nil && a.Is6()
}

// JoinAnd names names in a sentence: "a", "a and b", "a, b and c".
func JoinAnd(names []string) string { return joinWords(names, " and ") }

// Names are names said in a sentence, services above all, written one way wherever they are
// (String, JoinAnd's), with the words that agree with them in number (Pick): a list written
// another way at one site reads as another kind of list.
type Names []string

// String is the names in a sentence: "db", "db and app", "db, app and files".
func (n Names) String() string { return JoinAnd(n) }

// Pick is one when n names one thing, else many (for example "it" or "them", "is" or "are").
func (n Names) Pick(one, many string) string {
	if len(n) == 1 {
		return one
	}
	return many
}

// JoinOr names names in a sentence of a choice: "a", "a or b", "a, b or c".
func JoinOr(names []string) string { return joinWords(names, " or ") }

func joinWords(names []string, last string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + last + names[len(names)-1]
}

// Failure is an error with details (why it happens) and remedies (what
// to do about it: fixes and hints). Error() is the message alone, so
// wrapping keeps the usual "context: message" shape; Fail prints the
// rest under it. Also are failures of the same kind found with it (each
// data service without a label), which Fail says after it, each with its
// own message, in order. Err is its cause, in its chain (Unwrap): said after its details in
// its words (Logger.Words) unless Msg holds them already (Wrapf), so its said lines, its code
// and its interrupt travel with it.
type Failure struct {
	Msg      string
	Details  []string
	Remedies []Remedy
	Also     []*Failure
	Err      error
	// Code is the code of a message for the server's admin whose Msg is its Msg (Code.Msg), told
	// to the Logger's OnCode when it is said (SayErr).
	Code Code
	// worded: Msg holds Err's words (Wrapf), said no more.
	worded bool
}

// Error is its message, then its cause's text when the message does not hold it (Cause): any
// text of a Failure keeps why.
func (e *Failure) Error() string {
	if c := e.Cause(); c != nil {
		return e.Msg + ": " + c.Error()
	}
	return e.Msg
}

func (e *Failure) Unwrap() error { return e.Err }

// Refusal marks Err as a check's refusal: what it checks is wrong (a role held, a variable
// missing, a bind leaving its entry), against a check that could not tell (Docker not
// answering, a file unreadable). Said as Err is; a check run by a server's script exits
// remote.CheckRefusedExit for one (failCheck in cmd/devopsy), which its activity writes as
// refused, any other failure as failed.
type Refusal struct{ Err error }

func (r *Refusal) Error() string { return r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

// Refused is err marked as a check's refusal (Refusal), nil for nil.
func Refused(err error) error {
	if err == nil {
		return nil
	}
	return &Refusal{Err: err}
}

// Cause is the cause e says after its details, nil when its message holds it (Wrapf) or it
// has none.
func (e *Failure) Cause() error {
	if e.worded {
		return nil
	}
	return e.Err
}

// Wrapf is a Failure whose message format makes of args, as fmt.Errorf does, around the errors
// its %w name, its causes, with remedies: the words of a wrapper that needs its own fixes. Its
// Err is fmt.Errorf's error itself, so every %w stays in its chain.
func Wrapf(remedies []Remedy, format string, args ...any) *Failure {
	e := fmt.Errorf(format, args...)
	return &Failure{Msg: e.Error(), Err: e, Remedies: remedies, worded: true}
}

// Said is the failure of a devopsy whose stderr its caller held (Held: a door's refusal, through
// report on its side, a code for the admin among them), made only when it proved an error line
// (Logger.Settle), Err the error under it: that line is the one error, and a caller passes Held
// on in order as it was said (by Logger.Words), never folds its lines into a line of its own, so
// a code's first line stays the first, a caller that goes on past it saying it as a warning.
type Said struct {
	Held *Held
	Err  error
	// said is the level Held was passed on at plus one (Logger.sayHeld), 0 before: it is passed on
	// once, however many messages say an error holding it.
	said atomic.Int32
}

// saidAs is the level e's Held was passed on at, TraceLevel before it was.
func (e *Said) saidAs() Level {
	if n := e.said.Load(); n > 0 {
		return Level(n - 1)
	}
	return TraceLevel
}

// Error is the lines Held proved, else, with none, the error under them.
func (e *Said) Error() string {
	if own := e.Held.own(); len(own) > 0 || e.Err == nil {
		return strings.Join(own, "\n")
	}
	return e.Err.Error()
}

func (e *Said) Unwrap() error { return e.Err }

// OnOneLine is text, another machine's words or an error's lines (errors.Join), on one line
// within this devopsy's own message, its rows joined with "; " whatever ends them (a newline, a
// carriage return): a row of its own would read as a line of this devopsy's. What is left is
// escaped where it is said (Copyable).
func OnOneLine(text string) string {
	var rows []string
	for _, row := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if row = strings.TrimSpace(row); row != "" {
			rows = append(rows, row)
		}
	}
	return strings.Join(rows, "; ")
}

// OneLine is err's words on one line, for a record or a status line: a Said's error line with no
// prefix (its code first, when it has one), any other error's text with its spaces joined.
func OneLine(err error) string {
	if s, ok := SaidIn(err); ok {
		for _, l := range s.Held.own() {
			if first, ok := strings.CutPrefix(l, Head(ErrorLevel)); ok {
				return first
			}
		}
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// SaidIn is the Said in err's chain, if there is one with an error line: one with none (a door
// that exited with nothing on its stderr) said nothing, and is its error under them.
func SaidIn(err error) (*Said, bool) {
	var s *Said
	if errors.As(err, &s) && s.Held.provedError() {
		return s, true
	}
	return nil, false
}

// Errorf is a Failure with a formatted message and details.
func Errorf(details []string, format string, args ...any) *Failure {
	return &Failure{Msg: fmt.Sprintf(format, args...), Details: details}
}

// Details are err's, when a Failure is in its chain.
func Details(err error) []string {
	var e *Failure
	if errors.As(err, &e) {
		return e.Details
	}
	return nil
}

// Also are the failures err carries after its own (Failure.Also), when a
// Failure is in its chain.
func Also(err error) []*Failure {
	var e *Failure
	if errors.As(err, &e) {
		return e.Also
	}
	return nil
}

// Remedies are err's, when a Failure is in its chain.
func Remedies(err error) []Remedy {
	var e *Failure
	if errors.As(err, &e) {
		return e.Remedies
	}
	return nil
}

// escapeControls is s with each control character but a tab (C0, DEL, C1), each byte that is
// no UTF-8 (an 8-bit terminal reads 0x9b as a control sequence) and each bidi control (which
// reorders the rest of the row) escaped (escapeRune). Every byte of a valid character goes
// through: a pipe or a file takes them as they are; a terminal outside a UTF-8 locale gets them
// escaped where devopsy writes to it (speak, Stream).
func escapeControls(s string) string { return escapeIn(s, true) }

// escapeIn is s escaped as escapeRune escapes each of its characters for a terminal that reads
// UTF-8 (utf8Term) or not.
func escapeIn(s string, utf8Term bool) string {
	clean := true
	for i := 0; i < len(s) && clean; {
		r, n := utf8.DecodeRuneInString(s[i:])
		clean = escapeRune(r, s[i:i+n], utf8Term) == ""
		i += n
	}
	if clean {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if e := escapeRune(r, s[i:i+n], utf8Term); e != "" {
			b.WriteString(e)
		} else {
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// escapeRune is the one escape of a character, r with its bytes c, for a terminal that reads
// UTF-8 (utf8Term) or not, "" when it shows as it is: a byte that is no UTF-8, and outside UTF-8
// each byte of any character from 0x80 up, as \x<hex>; a control character but a tab as
// \x<hex>; a bidi control as \u<hex>. Copyable and a server's bytes on a Stream both escape
// by it.
func escapeRune(r rune, c string, utf8Term bool) string {
	switch {
	case r == utf8.RuneError && len(c) == 1, r >= 0x80 && !utf8Term:
		var b strings.Builder
		for k := 0; k < len(c); k++ {
			fmt.Fprintf(&b, `\x%02x`, c[k])
		}
		return b.String()
	case isControl(r):
		return fmt.Sprintf(`\x%02x`, r)
	case bidi(r):
		return fmt.Sprintf(`\u%04x`, r)
	}
	return ""
}

// escapeHigh is text, devopsy's own (its controls and colors its own), with each byte of a
// character from 0x80 up escaped: for a terminal outside a UTF-8 locale (speak).
func escapeHigh(text string) string {
	if !strings.ContainsFunc(text, func(r rune) bool { return r >= 0x80 }) {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			fmt.Fprintf(&b, `\x%02x`, text[i])
		} else {
			b.WriteByte(text[i])
		}
	}
	return b.String()
}

// Escaped says whether Copyable escapes the character r: a control character but a tab (C0,
// DEL, C1), or a bidi control.
func Escaped(r rune) bool { return isControl(r) || bidi(r) }

func isControl(r rune) bool { return r != '\t' && (r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0) }
