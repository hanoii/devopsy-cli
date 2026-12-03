package report

import (
	"strings"
	"testing"
)

// BUG (review round 2, failing): once a stream's token is known, a frame's start or end byte from
// any program takes the hex digits after it out of the output for good, up to 32, whoever wrote
// them (ProofReader.frame and end return 1+k with no text). That is what round 1's fixes of the
// token oracle (digits go by shape) and of the late frame half (no pause, held digits show
// nothing when let go) add up to: ProofReader's comment says every other byte passes as it
// came, and "waiting hides nothing", but the digits are another program's output and they never
// show, on the screen or in the session's log.
//
// So a program that leaves one RS or US on the session's stderr (a hostile step, a tool that
// separates records with them, a binary dumped there) cuts the start off the next line written,
// its own or the next program's: "error: disk full" shows as "rror: disk full", "failed to
// solve" as "iled to solve", "denied" as "nied"; a line that is only hex digits (an exit code, a
// status, a release's id, a digest's start) shows as an empty one; and what a session's last
// write leaves after one is dropped at its end.
//
// No whole warning or error of more than 32 hex digits can be hidden this way, and nothing
// after the digits is delayed. What the reader shows must still not depend on the token (round
// 1), and a token cut in its digits must still show none of them, so a fix goes by shape alone
// and drops nothing: each digit masked (for example as "?"), or as it came where it cannot be
// a token's (32 digits that are not the token). The test takes either: every byte another
// program wrote but the RS or US itself shows as a character, a hex digit as itself or as a
// mask.
func TestReview2DigitsAfterAnotherProgramsFrameByteShow(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		writes []string
	}{
		{"the next program's error after an unended start", []string{"step 1 \x1e", "error: disk full\n"}},
		{"the next program's failure after an unended end", []string{"step 1 \x1f", "failed to solve: denied\n"}},
		{"a line of digits after a record's separator", []string{"\x1e404\n", "\x1e20261203101500\n"}},
		{"32 digits that are not the token", []string{"sum \x1e" + strings.Repeat("ab", 16) + " ok\n"}},
		{"a session's last bytes", []string{"exit \x1f1"}},
	} {
		rec := &recorder{}
		r := NewProofReader(rec)
		_, _ = r.Write([]byte(announce))
		wrote := ""
		for _, w := range c.writes {
			_, _ = r.Write([]byte(w))
			wrote += w
		}
		r.Flush()
		want := strings.NewReplacer("\x1e", "", "\x1f", "").Replace(wrote)
		got := rec.String()
		same := len(got) == len(want)
		for i := 0; same && i < len(want); i++ {
			same = got[i] == want[i] || hexDigit(want[i]) && got[i] != '\n'
		}
		if !same {
			t.Errorf("%s: wrote %q, the reader shows %q, want %q (a hex digit as it came or masked)", c.name, wrote, got, want)
		}
	}
}
