package remote

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// proofLeaks, set only in the tests' builds (-ldflags -X, or a TestMain in process), is a file
// that records each session whose stderr, past its reader, still holds a frame's start or end
// or an announcement (a frame or a token shown unread), or a line that starts as devopsy's
// (report.Prefix) unproven: a server's devopsy that said a line around its proof. The tests fail
// on any. A session's stdout is its result, which its caller may parse (--log's server log, an
// export's tar), and is not checked.
var proofLeaks string

// ProofForgedEnv set lets a test's own forged frames, announcements and lines through that check:
// a hostile test's, whose session prints them on purpose. Read only when the check is on.
const ProofForgedEnv = "DEVOPSY_TEST_PROOF_FORGED"

// announcement is a token announced (report.ProofAnnounce): a script's text that says how to
// announce one (a fake ssh echoing it) is none.
var announcement = regexp.MustCompile(regexp.QuoteMeta(report.ProofAnnounce) + `[0-9a-f]{32}`)

// LeaksProof says whether b holds a frame's start or end or a token announced: what a session's
// stderr past its reader, whatever a test's operator printed and any file under a test's roots but
// a release's logs that devopsy frames and their tokens (ServerLogFile, SnapshotLogFile,
// ProofsFile) must never hold.
func LeaksProof(b []byte) bool {
	return bytes.ContainsAny(b, "\x1e\x1f") || LeaksToken(b)
}

// LeaksToken says whether b holds a token announced: what LeaksProof finds in a file of no text,
// whose bytes may be anything.
func LeaksToken(b []byte) bool { return announcement.Match(b) }

// leakSink is a session's sink, checked for what proofLeaks records when the check is on.
func leakSink(s report.Sink) report.Sink {
	if proofLeaks == "" || os.Getenv(ProofForgedEnv) != "" {
		return s
	}
	return leakSinkOf{Sink: s, w: &leakWriter{w: s, record: proofLeaks}}
}

type leakSinkOf struct {
	report.Sink
	w *leakWriter
}

func (l leakSinkOf) Write(p []byte) (int, error) { return l.w.Write(p) }

// leakWriter passes everything to w, recording in record what holds a frame's start or end or
// an announcement, and each line that starts as devopsy's: past the reader, every line is plain.
type leakWriter struct {
	w      io.Writer
	record string
	// head is the current line's first bytes, up to report.Prefix's length; line the line so far
	// once it starts as devopsy's.
	head, line []byte
	devopsy    bool
}

func (l *leakWriter) Write(p []byte) (int, error) {
	if LeaksProof(p) {
		l.say(fmt.Sprintf("a session's stderr passed its reader with %q", p))
	}
	for _, c := range p {
		switch {
		case c == '\n':
			if l.devopsy {
				l.say(fmt.Sprintf("a session's stderr passed its reader with a line of devopsy's unproven: %q", l.line))
			}
			l.head, l.line, l.devopsy = l.head[:0], l.line[:0], false
		case l.devopsy:
			l.line = append(l.line, c)
		case len(l.head) < len(report.Prefix):
			l.head = append(l.head, c)
			if string(l.head) == report.Prefix {
				l.devopsy, l.line = true, append(l.line[:0], l.head...)
			}
		}
	}
	return l.w.Write(p)
}

// say records what is wrong, and the command whose session it was.
func (l *leakWriter) say(what string) {
	if f, err := os.OpenFile(l.record, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
		fmt.Fprintf(f, "%s (devopsy %q)\n", what, os.Args[1:])
		f.Close()
	}
}
