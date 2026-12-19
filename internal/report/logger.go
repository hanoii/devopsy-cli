package report

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Logger writes what devopsy says: Lines, filtered by the verbosity,
// masked, painted when color is on, in one write per message so two
// writers never interleave its lines. Its methods never fail: what a
// message cannot reach is lost, never fatal.
type Logger struct {
	w       io.Writer
	color   bool
	verbose int
	mask    func(string) string
	tee     func(string)
	// OnCode, where set, is told each code a message for the server's admin says (SayCode,
	// SayForAdmin, a Failure's Code through SayErr), before it is said and at any level: the
	// activity log's record of it. Its copies (WithMask, Tee) keep it.
	OnCode func(Code)
}

// New is a Logger writing to w: painted when color, debug lines shown
// from verbose 1 (-v), trace lines from 2 (-vv).
func New(w io.Writer, color bool, verbose int) *Logger {
	return &Logger{w: w, color: color, verbose: verbose}
}

var std = New(os.Stderr, false, 0)

// Default is the Logger the package functions use, set once by main.
func Default() *Logger { return std }

// SetDefault makes l the Logger the package functions use.
func SetDefault(l *Logger) { std = l }

// WithMask is a copy of l that passes every line through mask first (a
// project's secrets).
func (l *Logger) WithMask(mask func(string) string) *Logger {
	c := *l
	c.mask = mask
	return &c
}

// Tee is a copy of l that also gives every line it writes, unpainted, to
// f (a release's log).
func (l *Logger) Tee(f func(line string)) *Logger {
	c := *l
	c.tee = f
	return &c
}

// To is a copy of l writing to w (the terminal itself, a session's
// colored writer).
func (l *Logger) To(w io.Writer) *Logger {
	c := *l
	c.w = w
	return &c
}

// Writer is what l writes to, for a copy of l writing through it (To).
func (l *Logger) Writer() io.Writer { return l.w }

// Color says whether l paints.
func (l *Logger) Color() bool { return l.color }

// Verbose is l's verbosity: 0, 1 (-v) or 2 (-vv).
func (l *Logger) Verbose() int { return l.verbose }

// Shows says whether l writes lines of level lv.
func (l *Logger) Shows(lv Level) bool {
	switch lv {
	case TraceLevel:
		return l.verbose > 1
	case DebugLevel:
		return l.verbose > 0
	}
	return true
}

// Say writes msg, its details and its remedies at level lv (Lines).
func (l *Logger) Say(lv Level, msg string, details []string, remedies ...Remedy) {
	if !l.Shows(lv) {
		return
	}
	l.write(Lines(lv, msg, details, remedies))
}

// PassOn writes lines, devopsy's own lines said elsewhere already (Said: a door's, through
// report on its side), as they were said: masked, teed, painted and proven as Say's, never
// reworded, so a code's first line stays the first. Only lines another devopsy proved come here,
// never ones read by their words: they go out as this devopsy's own.
func (l *Logger) PassOn(lines string) {
	l.write(strings.Split(strings.TrimSuffix(lines, "\n"), "\n"))
}

// replay passes h, what a devopsy said on a stderr its caller held, on through l as it was said, in
// order (Held.PassOn): its proven lines as l's own, masked, teed, painted and proven as PassOn's,
// and every other byte as it came, masked, never as devopsy's. At any level but the error level
// the command goes on, and an error line h proved is said as a warning (goingOn).
func (l *Logger) replay(h *Held, lv Level) { h.PassOn(replaying{l, lv == ErrorLevel}) }

// replaying is l as the Prover a Held passes on to (replay): failing keeps an error line an
// error, the command failing with it.
type replaying struct {
	l       *Logger
	failing bool
}

func (r replaying) Write(b []byte) (int, error) {
	text := string(b)
	if r.l.mask != nil {
		text = r.l.mask(text)
	}
	_, _ = io.WriteString(r.l.w, text)
	return len(b), nil
}

func (r replaying) Own(text string) bool {
	if !r.failing {
		text = goingOn(text)
	}
	r.l.PassOn(text)
	return true
}

// goingOn is text, lines a held devopsy proved, as a command that goes on past them says them: an
// error line as a warning, only its level's tag changed, its words, details and remedies kept,
// since an error means the command fails and anything that goes on is a warning.
func goingOn(text string) string {
	lines := strings.SplitAfter(text, "\n")
	for i, line := range lines {
		if rest, ok := strings.CutPrefix(line, Head(ErrorLevel)); ok {
			lines[i] = Head(WarnLevel) + rest
		}
	}
	return strings.Join(lines, "")
}

// Settle is what a caller says of h, a devopsy's stderr it held (Holding), once that devopsy
// ended with err: the one way for every holder (a door's quiet ask, a docker that is the door's
// client, a compose listing), so that one error is said either way and nothing is hidden,
// reordered or renamed.
//   - With err nil, h is passed on now through l as it was said, the command going on (replay):
//     nothing held says nothing.
//   - With an error line h proved, that line is the one error: h itself (Said), replayed in order
//     where the error is said (Words), the caller adding no error of its own (SayErr says what
//     wraps it as the outcome), or a warning where the caller goes on.
//   - With none, the error is the caller's own, which own makes of h's other words (its lines but
//     blank ones, joined by ": ", "" with none) and err, the lines h proved (warnings) passed on
//     now through l first.
func (l *Logger) Settle(h *Held, err error, own func(words string, err error) error) error {
	switch {
	case err == nil:
		l.replay(h, WarnLevel)
		return nil
	case h.provedError():
		return &Said{Held: h, Err: err}
	}
	proven, other := h.Lines()
	if len(proven) > 0 {
		l.PassOn(strings.Join(proven, "\n"))
	}
	return own(strings.Join(other, ": "), err)
}

// Words is err as a detail of a message says it, the message's level unknown here: its words at the
// warning level (wordsAt), a held devopsy's error line passed on as a warning, never a second
// error beside the message's own.
func (l *Logger) Words(err error) string { return l.wordsAt(WarnLevel, err) }

// wordsAt is err as a message at lv says it: its text, or, for a held devopsy's failure in its own
// words (Said), what it held passed on first (sayHeld) and its text with "as said above" in place
// of the lines it proved, so a wrapper's own words ("docker inspect: ...") stay: folded into a
// message, a code's first line would no longer be the first. The one place an error's said lines
// become words (SayErr, Sayf, SayAll and every detail made of an error), whatever lv l shows.
func (l *Logger) wordsAt(lv Level, err error) string {
	if s, ok := SaidIn(err); ok {
		l.sayHeld(s, lv)
	}
	return wordsOf(err)
}

// sayHeld passes s's Held on through l (replay) as a message at lv says it: at the error level as
// it was said, the command failing with it; at any other, shown or not, the command going on, its
// error line a warning, never lower. Once only, whichever message says it first (Said.saidAs),
// every later one saying "as said above" alone; through a Logger that writes nowhere
// (io.Discard), not at all, kept for one that writes.
func (l *Logger) sayHeld(s *Said, lv Level) {
	if l.w == io.Discard {
		return
	}
	if lv != ErrorLevel {
		lv = WarnLevel
	}
	if s.said.CompareAndSwap(0, int32(lv)+1) {
		l.replay(s.Held, lv)
	}
}

// GoesOn is what a caller that goes on past err, dropping it, says of it: the lines a held
// devopsy said in it (a Said), passed on at the warning level (wordsAt); nothing of any other
// error.
func (l *Logger) GoesOn(err error) {
	if s, ok := SaidIn(err); ok {
		l.sayHeld(s, WarnLevel)
	}
}

// outcome is lv for what wraps a held devopsy's error said above (Said, SaidIn): info at the
// error level, its outcome, as a refusal's is, when that line was said as an error, the one
// error; lv otherwise, an error said once as a warning still failing here. A join of a Said and
// another failure (no caller makes one) takes that outcome too, the other's words at info.
func outcome(lv Level, err error) Level {
	if s, said := SaidIn(err); said && lv == ErrorLevel && s.saidAs() == ErrorLevel {
		return InfoLevel
	}
	return lv
}

// failuresIn are the Failures in err's chain, the outer first, through every error it wraps.
func failuresIn(err error) []*Failure {
	var out []*Failure
	var walk func(error)
	walk = func(e error) {
		for e != nil {
			if f, ok := e.(*Failure); ok {
				out = append(out, f)
			}
			switch u := e.(type) {
			case interface{ Unwrap() []error }:
				for _, x := range u.Unwrap() {
					walk(x)
				}
				return
			case interface{ Unwrap() error }:
				e = u.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return out
}

// wordsOf is err's text with "as said above" in place of the lines a Said in its chain said,
// passed on already.
func wordsOf(err error) string {
	if s, ok := SaidIn(err); ok {
		return strings.Replace(err.Error(), s.Error(), asSaidAbove, 1)
	}
	return err.Error()
}

// asSaidAbove stands in a message for the lines an error carries said already (Words).
const asSaidAbove = "as said above"

// Sayf says, at lv, the message format makes of args, as fmt.Sprintf does, each error among
// them in its words at lv (wordsAt), the outcome of a held devopsy's error said above
// (outcome); nothing at a level l does not show but a held devopsy's lines, never hidden.
func (l *Logger) Sayf(lv Level, format string, args ...any) {
	args = slices.Clone(args)
	said := lv
	for i, a := range args {
		if err, ok := a.(error); ok {
			args[i] = l.wordsAt(lv, err)
			said = min(said, outcome(lv, err))
		}
	}
	if !l.Shows(lv) {
		return
	}
	l.Say(said, fmt.Sprintf(format, args...), nil)
}

// write writes lines in one write, each masked, teed and painted; to a writer that proves them (a
// Prover with a session's token) framed and never painted, the operator painting a proven line
// itself.
func (l *Logger) write(lines []string) {
	said := make([]string, len(lines))
	for i, line := range lines {
		if l.mask != nil {
			line = l.mask(line)
		}
		if l.tee != nil {
			l.tee(line)
		}
		said[i] = line
	}
	if p, ok := l.w.(Prover); ok && p.Own(strings.Join(said, "\n")+"\n") {
		return
	}
	var b strings.Builder
	for _, line := range said {
		if l.color {
			line = PaintOwn(line)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	// On a terminal, a server's unended row ends first (speak): this devopsy's line starts a
	// row of its own.
	speak(l.w, b.String())
}

// Info says what devopsy does, or did.
func (l *Logger) Info(msg string, details ...string) { l.Say(InfoLevel, msg, details) }

// Warn says something needs attention while the command goes on.
func (l *Logger) Warn(msg string, details ...string) { l.Say(WarnLevel, msg, details) }

// Error says why the command fails.
func (l *Logger) Error(msg string, details ...string) { l.Say(ErrorLevel, msg, details) }

// Fail says why the command fails, from err: its message, then the
// details and fixes a Failure in its chain carries, then more fixes.
func (l *Logger) Fail(err error, more ...Remedy) { l.SayErr(ErrorLevel, err, more...) }

// SayErr says err whole at lv, as Fail does at ErrorLevel: its message, the details and fixes
// a Failure in its chain carries, then more fixes, then each failure it carries after its own
// (Failure.Also). Lines it carries as said (Said) are passed on first as they were said, and
// its message then says "as said above" in their place (wordsAt), so a wrapper's own words
// ("...: nothing imported") stay; one that is those lines alone, with no detail, fix or
// failure of its own to say under "as said above", says nothing more. Nothing at a level l
// does not show but those lines, never hidden.
func (l *Logger) SayErr(lv Level, err error, more ...Remedy) {
	// The first code the chain carries (Failure.Code), told whether or not it shows.
	for _, f := range failuresIn(err) {
		if f.Code.ID != "" {
			l.codeSaid(f.Code)
			break
		}
	}
	msg := l.wordsAt(lv, err)
	if !l.Shows(lv) {
		return
	}
	// Every Failure in the chain says its details and fixes, the outer first (a Wrapf of one keeps
	// the inner one's), and the first cause a message does not hold is said as a detail, its text
	// taken out of the message.
	var details []string
	var fixes []Remedy
	var also []*Failure
	caused := false
	for _, f := range failuresIn(err) {
		details = append(details, f.Details...)
		fixes = append(fixes, f.Remedies...)
		also = append(also, f.Also...)
		if c := f.Cause(); c != nil && !caused {
			msg = strings.Replace(msg, wordsOf(f), f.Msg, 1)
			details = append(details, wordsOf(c))
			caused = true
		}
	}
	fixes = append(fixes, more...)
	// Said lines alone, with nothing else to say under them, are said once they are passed on, at
	// this level or, below the error level, at any.
	if _, said := SaidIn(err); said && msg == asSaidAbove && len(details) == 0 && len(fixes) == 0 && len(also) == 0 && outcome(lv, err) != ErrorLevel {
		return
	}
	l.Say(outcome(lv, err), msg, details, fixes...)
	for _, f := range also {
		l.Say(lv, f.Msg, f.Details, f.Remedies...)
	}
}

// SayAll says err at lv as one message with each failure it carries after its own
// (Failure.Also) on a detail line under it, its own in its words at lv (wordsAt): several
// failures said together. With about, about is the message, and err's own words its first
// detail.
func (l *Logger) SayAll(lv Level, about string, err error) {
	lines := []string{l.wordsAt(lv, err)}
	if !l.Shows(lv) {
		return
	}
	for _, f := range Also(err) {
		lines = append(lines, f.Msg)
	}
	if about == "" {
		about, lines = lines[0], lines[1:]
	}
	l.Say(outcome(lv, err), about, lines)
}

// Debug says what devopsy runs, shown with -v.
func (l *Logger) Debug(msg string, details ...string) { l.Say(DebugLevel, msg, details) }

// Trace says the detail of what devopsy runs (scripts), shown with -vv.
func (l *Logger) Trace(msg string, details ...string) { l.Say(TraceLevel, msg, details) }

// LineReader reads an answer: a bufio.Reader, shared by every prompt on
// one input so a buffered line is never lost.
type LineReader interface {
	ReadString(delim byte) (string, error)
}

// Prompt writes question as a prompt, bold cyan when painting, with no
// newline: the answer follows on the same line. For answers read some
// other way (a hidden one); Ask reads a line.
func (l *Logger) Prompt(question string) {
	line := Prefix + question + " "
	if l.mask != nil {
		line = l.mask(line)
	}
	if l.tee != nil {
		l.tee(strings.TrimRight(line, " "))
	}
	if l.color {
		line = boldCyan + line + reset
	}
	speak(l.w, line)
}

// EndPrompt ends a prompt's line when the answer was read without echo
// (a hidden one), so what follows starts on a line of its own.
func (l *Logger) EndPrompt() { speak(l.w, "\n") }

// Ask prompts question and reads one line from in, trimmed.
func (l *Logger) Ask(in LineReader, question string) string {
	l.Prompt(question)
	line, _ := in.ReadString('\n')
	// The terminal's echo of the Enter ended the prompt's row.
	answered(l.w)
	return strings.TrimSpace(line)
}

// Confirm asks a yes or no question: true only for y or yes.
func (l *Logger) Confirm(in LineReader, question string) bool {
	a := strings.ToLower(l.Ask(in, question+" [y/N]"))
	return a == "y" || a == "yes"
}

// Input asks for a value: def when the answer is empty.
func (l *Logger) Input(in LineReader, question, def string) string {
	q := question + ":"
	if def != "" {
		q = question + " [" + def + "]:"
	}
	if a := l.Ask(in, q); a != "" {
		return a
	}
	return def
}

// ConfirmName asks to type name, what of names (for example "this server's hostname"), to go
// on: true only when it was. The name comes last, before what is typed.
func (l *Logger) ConfirmName(in LineReader, of, name string) bool {
	return l.Ask(in, "to go on, type "+of+", "+name+":") == name
}

// Say writes msg, its details and its remedies at level lv, through
// Default.
func Say(lv Level, msg string, details []string, remedies ...Remedy) {
	std.Say(lv, msg, details, remedies...)
}

// Info says what devopsy does, or did, through Default.
func Info(msg string, details ...string) { std.Info(msg, details...) }

// Warn says something needs attention, through Default.
func Warn(msg string, details ...string) { std.Warn(msg, details...) }

// Error says why the command fails, through Default.
func Error(msg string, details ...string) { std.Error(msg, details...) }

// Fail says why the command fails, from err, through Default.
func Fail(err error, more ...Remedy) { std.Fail(err, more...) }

// SayErr says err whole at lv, through Default.
func SayErr(lv Level, err error, more ...Remedy) { std.SayErr(lv, err, more...) }

// SayAll says err and the failures it carries as one message, through Default.
func SayAll(lv Level, about string, err error) { std.SayAll(lv, about, err) }

// Debug says what devopsy runs (-v), through Default.
func Debug(msg string, details ...string) { std.Debug(msg, details...) }
