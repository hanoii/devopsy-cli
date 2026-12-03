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
// or an announcement: a frame or a token shown unread. The tests fail on any. A session's
// stdout is its result, which its caller may parse (--log's server log, an export's tar), and
// is not checked.
var proofLeaks string

// ProofForgedEnv set lets a test's own forged frames and announcements through that check: a
// hostile test's, whose session prints them on purpose. Read only when the check is on.
const ProofForgedEnv = "DEVOPSY_TEST_PROOF_FORGED"

// announcement is a token announced (report.ProofAnnounce): a script's text that says how to
// announce one (a fake ssh echoing it) is none.
var announcement = regexp.MustCompile(regexp.QuoteMeta(report.ProofAnnounce) + `[0-9a-f]{32}`)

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
// an announcement.
type leakWriter struct {
	w      io.Writer
	record string
}

func (l *leakWriter) Write(p []byte) (int, error) {
	if bytes.ContainsAny(p, "\x1e\x1f") || announcement.Match(p) {
		if f, err := os.OpenFile(l.record, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			fmt.Fprintf(f, "a session's stderr passed its reader with %q\n", p)
			f.Close()
		}
	}
	return l.w.Write(p)
}
