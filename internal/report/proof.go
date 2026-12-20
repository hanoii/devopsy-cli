package report

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

// The proof: how a server's devopsy tells the operator which lines on a session's stderr are its
// own. A script's head makes a token on the server, 32 hex digits, and says it once (ProofAnnounce);
// devopsy's own writers frame each of their lines with it (Frames), and a reader (ProofReader)
// takes a frame for devopsy's only with that token at both its ends. A build, a step, compose or a
// container prints whatever words it likes, but never the token, which only devopsy's own
// processes hold: what they print is plain output however it starts.

// ProofAnnounce starts the line a session's head says once on its stderr, its token after it: the
// reader of that session takes the first one and shows it nowhere.
const ProofAnnounce = "devopsy-internal-proof "

// Announce says token on w as a session's head does (ProofAnnounce), for a stream whose token its
// devopsy makes itself (a sync child's session): its reader takes it as the head's.
func Announce(w io.Writer, token string) error {
	_, err := io.WriteString(w, ProofAnnounce+token+"\n")
	return err
}

// ProofEnv is the variable a devopsy gets the token of the stream it writes to through: set for
// that one process alone, never exported, and taken out of its environment by the devopsy before
// anything else (remote.ProofEnv, the same).
const ProofEnv = "DEVOPSY_INTERNAL_PROOF"

// ProofFDEnv is the variable naming a descriptor a project's file inherits, open on an unlinked
// file holding the token: a devopsy that file calls reads the token there, and no variable a
// compose file could pass into a container holds it.
const ProofFDEnv = "DEVOPSY_INTERNAL_PROOF_FD"

// WithProof is env with token as ProofEnv, or with none for "", no ProofEnv or ProofFDEnv it held
// kept: for a devopsy whose stderr its starter passes on as it came, or reads apart by token.
func WithProof(env []string, token string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, ProofEnv+"=") && !strings.HasPrefix(kv, ProofFDEnv+"=") {
			out = append(out, kv)
		}
	}
	if token != "" {
		out = append(out, ProofEnv+"="+token)
	}
	return out
}

// NewToken is a token of a devopsy's own, 16 random bytes as 32 hex digits, for one it starts and
// reads apart when it holds no session's (a held answer outside a session, a root run).
func NewToken() (string, error) {
	b := make([]byte, tokenLen/2)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

const (
	// frameStart and frameEnd open and close a frame, each followed by the token: RS and US,
	// control characters no line of devopsy's holds (Frames escapes them).
	frameStart = 0x1e
	frameEnd   = 0x1f
	// tokenLen is a token's length, in hex digits.
	tokenLen = 32
	// maxFrame is the most a frame takes, its ends and newline included: one write a pipe keeps
	// whole (PIPE_BUF on Linux). A longer one is plain output (ProofReader).
	maxFrame = 4096
	// FrameWrite is the most one write of frames takes (Frames, a script's framed lines): under
	// maxFrame by a margin, so a relay's newline in front of it (Relay) keeps the write within a
	// pipe's atomic size.
	FrameWrite = maxFrame - 64
	// FrameOver is what a frame adds to its text: its start, token and kind, its end, token and
	// newline.
	FrameOver = 1 + tokenLen + 1 + 1 + tokenLen + 1
	// FrameRoom is the most text a frame holds: a longer line goes as parts of at most that many
	// bytes, cut at a character's start (Frames, and a script's framed lines alike).
	FrameRoom = FrameWrite - FrameOver
	// maxPart is the most a line given in parts holds before the reader takes it for no line of
	// devopsy's (a runaway): its parts so far are plain output.
	maxPart = 1 << 20
)

// A frame's kind, after its start's token: a whole line, or a part of one too long for a frame,
// its first, a middle one or its last; the same four for a line devopsy passes on from another
// server's devopsy (a sync's child's, Sink.Relayed). A middle or last part is never a line's start
// (ProofReader): with two writers at once, or one killed between its writes, a line's middle,
// which may be words devopsy quotes, never shows as a line of devopsy's.
var (
	ownKinds     = kinds{line: ':', first: '+', middle: '-', last: '.'}
	relayedKinds = kinds{line: '>', first: '[', middle: '=', last: ']'}
)

type kinds struct{ line, first, middle, last byte }

// place is where a frame's text goes in its line.
type place int

const (
	noKind place = iota
	wholeLine
	firstPart
	middlePart
	lastPart
)

// kindOf is kind k's place and whether it frames a relayed line; noKind for no kind.
func kindOf(k byte) (place, bool) {
	for _, ks := range []kinds{ownKinds, relayedKinds} {
		relayed := ks == relayedKinds
		switch k {
		case ks.line:
			return wholeLine, relayed
		case ks.first:
			return firstPart, relayed
		case ks.middle:
			return middlePart, relayed
		case ks.last:
			return lastPart, relayed
		}
	}
	return noKind, false
}

// ValidToken says whether s is a token: 32 lowercase hex digits.
func ValidToken(s string) bool {
	if len(s) != tokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Frames are text's lines (a newline ends each, the last one's optional) framed with token, as the
// writes to make: each line escaped first (escapeControls: no frame's start, end or newline inside
// it), a line too long for one frame cut into parts at a character's start, and frames put
// together in one write while they fit in FrameWrite, so a pipe never takes another writer's bytes
// inside a frame. relayed frames lines devopsy passes on from another server's devopsy.
func Frames(token, text string, relayed bool) [][]byte {
	ks := ownKinds
	if relayed {
		ks = relayedKinds
	}
	room := FrameRoom
	var out [][]byte
	var cur []byte
	add := func(kind byte, s string) {
		f := make([]byte, 0, FrameOver+len(s))
		f = append(f, frameStart)
		f = append(f, token...)
		f = append(f, kind)
		f = append(f, s...)
		f = append(f, frameEnd)
		f = append(f, token...)
		f = append(f, '\n')
		if len(cur)+len(f) > FrameWrite {
			out = append(out, cur)
			cur = nil
		}
		cur = append(cur, f...)
	}
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		l = escapeControls(l)
		if len(l) <= room {
			add(ks.line, l)
			continue
		}
		for first := true; ; first = false {
			if len(l) <= room {
				add(ks.last, l)
				break
			}
			cut := room
			for cut > 0 && !utf8.RuneStart(l[cut]) {
				cut--
			}
			kind := ks.middle
			if first {
				kind = ks.first
			}
			add(kind, l[:cut])
			l = l[cut:]
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// A Prover is the writer of a session's stderr on a server (cmd/devopsy's errOut, --say's): the
// bytes written to it pass as they are (a tool's output), and devopsy's own lines, given whole
// (Own), go framed with the session's token (Frames). A Logger writing to one gives it its lines.
type Prover interface {
	io.Writer
	// Own writes text, whole lines of devopsy's own, each ended by its newline as the Logger gives
	// them, framed; false when the writer holds no token, and then it wrote nothing.
	Own(text string) bool
}

// Proving is w as a Prover with token: "" proves nothing, and a Logger writes to w as to any
// writer.
func Proving(w io.Writer, token string) Prover { return proving{w, token} }

type proving struct {
	w     io.Writer
	token string
}

func (p proving) Write(b []byte) (int, error) { return p.w.Write(b) }

func (p proving) Own(text string) bool {
	if p.token == "" {
		return false
	}
	for _, f := range Frames(p.token, text, false) {
		_, _ = p.w.Write(f)
	}
	return true
}

// A Sink takes what a ProofReader read apart: the bytes no proof covers (Write), and each line
// devopsy proved, as its text with no newline: its own (Proven), or one it passed on from another
// server's devopsy (Relayed, the relay's mark first).
type Sink interface {
	io.Writer
	Proven(line string)
	Relayed(line string)
}

// PassingOn is a Sink passing what a reader read on to p: bytes as they came, and a proven line
// as devopsy's own line through p (Own), or as its text and a newline when p holds no token: a
// held answer said on as it was said. A relayed line goes as its text, never as p's own.
func PassingOn(p Prover) Sink { return passingOn{p} }

type passingOn struct{ p Prover }

func (s passingOn) Write(b []byte) (int, error) { return s.p.Write(b) }

func (s passingOn) Proven(line string) {
	if !s.p.Own(line + "\n") {
		_, _ = io.WriteString(s.p, line+"\n")
	}
}

func (s passingOn) Relayed(line string) { _, _ = io.WriteString(s.p, line+"\n") }

// Passed is a Sink passing what a reader read on to a Prover as PassingOn does, keeping the
// lines it proved: a devopsy's stderr said as it came, its failure then one it said (Failed).
type Passed struct {
	Sink
	held Held
}

// Passing is a Passed passing on to p.
func Passing(p Prover) *Passed { return &Passed{Sink: PassingOn(p)} }

func (s *Passed) Proven(line string) {
	s.held.Proven(line)
	s.Sink.Proven(line)
}

// Failed is err, the failure of the devopsy whose stderr s passed on, once that stderr ended: a
// Said already said at the error level when that devopsy proved an error line (Settle's test),
// so whoever says err says it as its outcome, info, "as said above" in place of those lines; err
// as it is otherwise.
func (s *Passed) Failed(err error) error {
	if err == nil || !s.held.provedError() {
		return err
	}
	said := &Said{Held: &s.held, Err: err}
	said.said.Store(int32(ErrorLevel) + 1)
	return said
}

// Held is what a devopsy said on a stderr its caller holds, as a ProofReader read it apart, in
// order: its own lines, proven, and every other byte. Only its own lines are devopsy's: a held
// answer's words become a Said, passed on as its caller's own, by them alone.
type Held struct{ parts []heldPart }

type heldPart struct {
	own  bool
	text string
}

func (h *Held) Write(p []byte) (int, error) {
	h.parts = append(h.parts, heldPart{text: string(p)})
	return len(p), nil
}

func (h *Held) Proven(line string) { h.parts = append(h.parts, heldPart{own: true, text: line}) }

// Relayed keeps a line another server's devopsy proved as other bytes: a held answer's own lines
// are the holder's to say as its own, never one it passed on.
func (h *Held) Relayed(line string) { _, _ = h.Write([]byte(line + "\n")) }

// PassOn writes h to p as it was said: other bytes as they came, devopsy's lines as p's own.
func (h *Held) PassOn(p Prover) {
	s := PassingOn(p)
	for _, x := range h.parts {
		if x.own {
			s.Proven(x.text)
		} else {
			_, _ = s.Write([]byte(x.text))
		}
	}
}

// Text is all h holds, its own lines each with a newline.
func (h *Held) Text() string {
	var b strings.Builder
	for _, x := range h.parts {
		b.WriteString(x.text)
		if x.own {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// own are the lines h proved, none for no Held.
func (h *Held) own() []string {
	if h == nil {
		return nil
	}
	own, _ := h.Lines()
	return own
}

// provedError says whether h proved an error line: its devopsy failed in its own words.
func (h *Held) provedError() bool {
	for _, l := range h.own() {
		if strings.HasPrefix(l, Head(ErrorLevel)) {
			return true
		}
	}
	return false
}

// Without is h but its other bytes' lines drop says to leave out (an answer its caller takes from
// them), its own lines and the rest in order as they were.
func (h *Held) Without(drop func(line string) bool) *Held {
	out := &Held{}
	var rest strings.Builder
	flush := func() {
		for _, l := range strings.SplitAfter(rest.String(), "\n") {
			if l != "" && !drop(strings.TrimRight(l, "\r\n")) {
				_, _ = out.Write([]byte(l))
			}
		}
		rest.Reset()
	}
	for _, x := range h.parts {
		if x.own {
			flush()
			out.Proven(x.text)
		} else {
			rest.WriteString(x.text)
		}
	}
	flush()
	return out
}

// Lines are h's own lines, and its other bytes' lines but blank ones, apart.
func (h *Held) Lines() (own, other []string) {
	var rest strings.Builder
	for _, x := range h.parts {
		if x.own {
			own = append(own, x.text)
		} else {
			rest.WriteString(x.text)
		}
	}
	for _, l := range strings.Split(rest.String(), "\n") {
		if l = strings.TrimRight(l, "\r"); strings.TrimSpace(l) != "" {
			other = append(other, l)
		}
	}
	return own, other
}

// Holding is what holds a devopsy's stderr for its caller: env to start it with, a token of its
// own made here when prove (WithProof; never the session's, which no held answer needs), the
// reader for its stderr, and the Held the reader fills, complete once flushed. With prove unset,
// or no token made, nothing is proven and all of it is another program's: the reader is given
// the token even when it is none, so it never takes one from an announcement in the program's
// words.
func Holding(env []string, prove bool) ([]string, *ProofReader, *Held) {
	h := &Held{}
	token := ""
	if prove {
		token, _ = NewToken()
	}
	r := NewProofReader(h).Token(token)
	return WithProof(env, token), r, h
}

// AsSink is w as a Sink: w itself when it is one, else a writer that gets a proven line as its text
// and a newline, so a writer that knows nothing of proofs loses the mark and never sees a frame.
func AsSink(w io.Writer) Sink {
	if s, ok := w.(Sink); ok {
		return s
	}
	return plainSink{w}
}

type plainSink struct{ io.Writer }

func (p plainSink) Proven(line string)  { _, _ = io.WriteString(p.Writer, line+"\n") }
func (p plainSink) Relayed(line string) { _, _ = io.WriteString(p.Writer, line+"\n") }

// Sinks is one Sink giving each of ws all it takes, in order (io.MultiWriter's, with the proofs):
// a session's stderr shown and logged.
func Sinks(ws ...io.Writer) Sink {
	s := make(sinks, len(ws))
	for i, w := range ws {
		s[i] = AsSink(w)
	}
	return s
}

type sinks []Sink

func (s sinks) Write(p []byte) (int, error) {
	for _, w := range s {
		if _, err := w.Write(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s sinks) Proven(line string) {
	for _, w := range s {
		w.Proven(line)
	}
}

func (s sinks) Relayed(line string) {
	for _, w := range s {
		w.Relayed(line)
	}
}

// A ProofReader reads a stream another devopsy writes (a session's stderr) apart into its sink:
// the lines framed with the stream's token, each whole, as proven lines, and every other byte as
// it came, with no frame's start or end and no token in it. The token is the one the stream's
// first announcement gives (ProofAnnounce, a token and a newline, nothing else), wherever it starts
// (after an ssh banner with no last newline, the row it ends), never shown, or one given (Token); a
// later announcement is plain output. A frame may start
// anywhere in a line; one cut short (no end before a newline or another frame's start) or too long
// is plain output with its start, and its end and token, taken out, so the token shows nowhere and
// a writer killed mid-frame leaves nothing the next writer could finish. A frame's start or end
// with no whole token after it goes alone, and the hex digits after it show by their shape only
// (stray): as they came when a byte that holds no frame ends them as words, or when they are a
// token's length, each as "?" when a newline, a frame's start or end or the stream's end ends them,
// a frame cut in its token by a short write. Nothing else is dropped, so a stray byte hides no word,
// and what shows of bytes that hold no whole token, and how long they wait, is the same whatever the
// token: a program that sees what the operator's devopsy shows of its guesses learns nothing of the
// token's digits. What could still be a frame waits for its rest however late it comes (ssh may
// deliver a frame in two packets): a pause letting it go would show the rest of a token cut in its
// digits as plain output; a start with the whole token is devopsy's alone, and waits for its end,
// a newline, maxFrame bytes or the stream's end. What could still be the first announcement waits
// for its rest too: what comes before it is the server's or ssh's, and its rest is the head's next
// write. Its writes may come from any goroutine.
type ProofReader struct {
	mu   sync.Mutex
	sink Sink
	// tokens are the stream's, one but for a server log's (a token each part): until one is known,
	// no line is proven. given says its reader gave them (Token, Tokens): such a stream announces
	// none, and an announcement in it, even with no token valid, is plain output.
	tokens []string
	given  bool
	// lineStart: the last plain byte ended a line, or none came yet.
	lineStart bool
	// held is what may still be a frame or the announcement, waiting for more.
	held []byte
	// part is a line whose parts came so far, of a relayed line with partRelayed; inPart says one
	// is pending.
	part        []byte
	inPart      bool
	partRelayed bool
}

// NewProofReader reads a stream into sink, taking its token from its announcement.
func NewProofReader(sink Sink) *ProofReader {
	return &ProofReader{sink: sink, lineStart: true}
}

// Token gives r the stream's token, for a stream that announces none (one whose token its reader
// made): a token that is none leaves every line plain.
func (r *ProofReader) Token(token string) *ProofReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.given = true
	if ValidToken(token) {
		r.tokens = []string{token}
	}
	return r
}

// Tokens gives r every token a stream's lines may be framed with, for one written by several
// sessions (a release's server log, its parts' tokens in its ProofsFile): one that is none is
// left out, and a frame ends with the token it started with.
func (r *ProofReader) Tokens(tokens ...string) *ProofReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.given = true
	for _, t := range tokens {
		if ValidToken(t) {
			r.tokens = append(r.tokens, t)
		}
	}
	return r
}

func (r *ProofReader) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data := p
	if len(r.held) > 0 {
		data = append(r.held, p...)
		r.held = nil
	}
	r.read(data, false)
	return len(p), nil
}

// Flush lets go of what r holds, as plain output: a frame's start, the announcement's, a line whose
// end never came.
func (r *ProofReader) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	held := r.held
	r.held = nil
	r.read(held, true)
	r.breakPart()
}

// read reads data; what may still be a frame or the announcement is held, unless final (the stream
// ended), when it is plain output.
func (r *ProofReader) read(data []byte, final bool) {
	var plain []byte
	put := func() {
		if len(plain) > 0 {
			_, _ = r.sink.Write(plain)
			plain = nil
		}
	}
	defer put()
	hold := func(from int) {
		put()
		r.held = append([]byte(nil), data[from:]...)
	}
	for i := 0; i < len(data); {
		c := data[i]
		if len(r.tokens) == 0 && !r.given {
			switch n, tok := announced(data[i:]); {
			case n < 0 && !final:
				hold(i)
				return
			case n > 0:
				// The first announcement is the stream's: a later one is a step's or a
				// container's. A row left open before it (a banner) ends first, so the lines
				// after it start rows of their own.
				r.tokens = []string{tok}
				if !r.lineStart {
					plain = append(plain, '\n')
					r.lineStart = true
				}
				i += n
				continue
			}
		}
		// A frame's start is read with no token too: a whole frame of another's token shows its
		// text alone (foreign), whatever the reader holds.
		if c == frameStart || len(r.tokens) > 0 && c == frameEnd {
			var n int
			var f frame
			if c == frameStart {
				n, f = r.frame(data[i:], final)
			} else {
				n, f = r.end(data[i:], final)
			}
			switch {
			case n < 0:
				hold(i)
				return
			case f.whole:
				put()
				r.proven(f.kind, f.text)
				r.lineStart = true
			default:
				plain = append(plain, f.text...)
				if len(f.text) > 0 {
					r.lineStart = false
				}
			}
			i += n
			continue
		}
		plain = append(plain, c)
		r.lineStart = c == '\n'
		i++
	}
}

// announced reads the announcement at b's start, by its whole shape only: ProofAnnounce, a token
// and a newline, a carriage return before it allowed. n is its length to take out, 0 for none, -1
// when b may still become one; tok its token. Words that only start as one (a script's text that
// says how to announce, echoed by a wrapper before the head) are none, and plain output.
func announced(b []byte) (n int, tok string) {
	if head := min(len(b), len(ProofAnnounce)); !bytes.Equal(b[:head], []byte(ProofAnnounce[:head])) {
		return 0, ""
	} else if head < len(ProofAnnounce) {
		return -1, ""
	}
	rest := b[len(ProofAnnounce):]
	if k := digitsIn(rest); k < tokenLen {
		if k == len(rest) {
			return -1, ""
		}
		return 0, ""
	}
	end := rest[tokenLen:]
	if len(end) > 0 && end[0] == '\r' {
		end = end[1:]
	}
	switch {
	case len(end) == 0:
		return -1, ""
	case end[0] != '\n':
		return 0, ""
	}
	return len(b) - len(end) + 1, string(rest[:tokenLen])
}

// frame is what a frame's start read: whole, a frame's kind and text; else the plain output it
// leaves, its start and token taken out.
type frame struct {
	whole bool
	kind  byte
	text  []byte
}

// digitsIn is how many of b's first bytes, up to a token's length, are hex digits: what follows a
// frame's start or end shows, or waits, by its shape alone, whatever the token.
func digitsIn(b []byte) int {
	k := 0
	for k < len(b) && k < tokenLen && hexDigit(b[k]) {
		k++
	}
	return k
}

func hexDigit(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' }

// isToken says whether b, a token's length of hex digits, is one of the stream's tokens, compared
// in a time that says nothing of the digits it shares with any.
func (r *ProofReader) isToken(b []byte) bool {
	ok := 0
	for _, t := range r.tokens {
		ok |= subtle.ConstantTimeCompare(b, []byte(t))
	}
	return ok == 1
}

// stray reads a frame's start or end that no whole token follows (b[0] is RS or US): how many
// bytes it took, -1 to wait for more (unless final), and what shows of it, by shape alone. The
// byte itself goes. Fewer digits than a token's, then a byte that is none of a digit, a frame's
// start or end and a newline, show as they came: they are words ("\x1eerror" shows its "e"). Fewer
// ended by a frame's start or end, a newline or the stream's end show each as "?": a frame cut
// in its token by a short write, which shows none of the token's first digits that way. A
// token's length of digits shows as it came. ok is false when the token follows b[0]: a frame's
// start or end, for the caller.
func (r *ProofReader) stray(b []byte, final bool) (n int, f frame, ok bool) {
	k := digitsIn(b[1:])
	switch {
	case k == tokenLen && r.isToken(b[1:1+tokenLen]):
		return 0, frame{}, false
	case k == tokenLen:
		return 1, frame{}, true
	case 1+k == len(b) && !final:
		return -1, frame{}, true
	case 1+k < len(b) && b[1+k] != frameStart && b[1+k] != frameEnd && b[1+k] != '\n':
		return 1, frame{}, true
	}
	return 1 + k, frame{text: bytes.Repeat([]byte{'?'}, k)}, true
}

// frame reads the frame starting at b[0] (frameStart): how many bytes it took, -1 to wait for
// more (unless final). A whole frame of a token the reader does not hold shows its text alone,
// unproven (foreign). One of its own cut short leaves its text as plain output and takes no
// further than what broke it (a newline, another frame's start, an end with no token), which is
// read again; one that ends with the token but no newline after it, its end and token taken out
// too. With no token of its own after it, it is a stray start (stray); with none held, a start
// that begins no whole frame is plain output.
func (r *ProofReader) frame(b []byte, final bool) (int, frame) {
	if k := digitsIn(b[1:]); k == tokenLen && !r.isToken(b[1:1+tokenLen]) || k < tokenLen && 1+k == len(b) && !final {
		switch n, text := foreign(b, final); {
		case n < 0:
			return -1, frame{}
		case n > 0:
			return n, frame{text: text}
		}
	}
	if len(r.tokens) == 0 {
		return 1, frame{text: b[:1]}
	}
	if n, f, ok := r.stray(b, final); ok {
		return n, f
	}
	head := 1 + tokenLen
	if head == len(b) {
		if final {
			return head, frame{}
		}
		return -1, frame{}
	}
	kind := b[head]
	if p, _ := kindOf(kind); p == noKind {
		return head, frame{}
	}
	start := head + 1
	for e := start; ; e++ {
		if e >= maxFrame {
			return e, frame{text: b[start:e]}
		}
		if e == len(b) {
			if final {
				return e, frame{text: b[start:e]}
			}
			return -1, frame{}
		}
		switch b[e] {
		case '\n', frameStart:
			return e, frame{text: b[start:e]}
		case frameEnd:
			k := digitsIn(b[e+1:])
			after := e + 1 + k
			// The end's token is the start's, which is the stream's (stray).
			same := k == tokenLen && subtle.ConstantTimeCompare(b[e+1:after], b[1:head]) == 1
			switch {
			case after == len(b) && !final && (k < tokenLen || same):
				return -1, frame{}
			case !same:
				// An end with no token: the text so far is plain output, and the end is read
				// again, a stray one.
				return e, frame{text: b[start:e]}
			case after < len(b) && b[after] == '\n' && after < maxFrame:
				return after + 1, frame{whole: true, kind: kind, text: b[start:e]}
			}
			return after, frame{text: b[start:e]}
		}
	}
}

// foreign reads a whole frame at b's start (b[0] is frameStart) by its shape alone: a token's
// length of hex digits, a kind, its text, a frame's end and the same digits. n is its length
// through the end's digits, text its text; 0 when b starts none (cut short by a newline, another
// frame's start or maxFrame, an end with other digits), -1 when b may still become one (unless
// final). The reader shows such a frame's text alone, a frame of another's token (a part of a
// server's log whose token was not kept, a step's or a container's forgery), so no token shows
// wherever it starts.
func foreign(b []byte, final bool) (int, []byte) {
	head := 1 + tokenLen
	if k := digitsIn(b[1:]); k < tokenLen {
		if 1+k == len(b) && !final {
			return -1, nil
		}
		return 0, nil
	}
	if head == len(b) {
		if final {
			return 0, nil
		}
		return -1, nil
	}
	if p, _ := kindOf(b[head]); p == noKind {
		return 0, nil
	}
	for e := head + 1; ; e++ {
		switch {
		case e >= maxFrame:
			return 0, nil
		case e == len(b) && final:
			return 0, nil
		case e == len(b):
			return -1, nil
		}
		switch b[e] {
		case '\n', frameStart:
			return 0, nil
		case frameEnd:
			k := digitsIn(b[e+1:])
			after := e + 1 + k
			switch {
			case k < tokenLen && after == len(b) && !final:
				return -1, nil
			case k == tokenLen && bytes.Equal(b[e+1:after], b[1:head]):
				return after, b[head+1 : e]
			}
			return 0, nil
		}
	}
}

// end reads a frame's end with no start (b[0] is frameEnd): it and the token after it go, the
// token shown nowhere, or it is a stray end (stray). -1 waits for more (unless final).
func (r *ProofReader) end(b []byte, final bool) (int, frame) {
	if n, f, ok := r.stray(b, final); ok {
		return n, f
	}
	return 1 + tokenLen, frame{}
}

// proven takes a whole frame: a whole line, given to the sink, or a part of one, kept until its
// last. A whole line leaves a pending one pending (another writer's line between two parts); a
// first part ends one pending as plain output; a middle or last part with none pending of its kind
// is plain output, never a line's start.
//
// Two writers each giving a line in parts at the same moment (parallel --snapshot-step calls each
// saying a line past FrameRoom) mix them: the second's first part ends the first's pending as plain
// output, and the first's later parts join the second's line. Accepted: every byte of such a line
// is devopsy's own, a part that is no first still never starts a line, and telling the writers
// apart would put an id in every part's kind, the script's frames included, for two long lines in
// the same instant.
func (r *ProofReader) proven(kind byte, text []byte) {
	p, relayed := kindOf(kind)
	if p == wholeLine {
		r.give(string(text), relayed)
		return
	}
	if p == firstPart {
		r.breakPart()
		r.part, r.inPart, r.partRelayed = append([]byte(nil), text...), true, relayed
		return
	}
	if !r.inPart || r.partRelayed != relayed || len(r.part)+len(text) > maxPart {
		r.breakPart()
		_, _ = r.sink.Write(append(append([]byte(nil), text...), '\n'))
		return
	}
	r.part = append(r.part, text...)
	if p == lastPart {
		line := string(r.part)
		r.part, r.inPart = nil, false
		r.give(line, relayed)
	}
}

// give hands the sink a proven line, or a relayed one.
func (r *ProofReader) give(line string, relayed bool) {
	if relayed {
		r.sink.Relayed(line)
	} else {
		r.sink.Proven(line)
	}
}

// breakPart lets go of a line whose last part never came, as plain output.
func (r *ProofReader) breakPart() {
	if r.inPart {
		_, _ = r.sink.Write(append(r.part, '\n'))
		r.part, r.inPart = nil, false
		r.lineStart = true
	}
}
