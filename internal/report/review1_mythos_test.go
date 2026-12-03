package report

import (
	"testing"
)

// BUG (review round 1, failing): the reader takes out of plain output as many of the token's
// digits as follow a frame's start or end (ProofReader.frame and end, tokenIn), and holds them
// back a pause only while they all match, so what it shows of a guess says how much of the
// guess was right. A program that prints guesses and sees what the operator's devopsy shows of
// them (a build whose CI log is public, read while it runs) learns the session's token a digit
// at a time, 16 guesses a digit, and frames its own lines with it: markers, errors and the
// log's kinds are then its to forge.
//
// What the reader shows of bytes that hold no whole token must not depend on the token: the
// same guesses read under two tokens show the same.
func TestProofReaderShowsGuessesAlikeWhateverTheToken(t *testing.T) {
	t.Parallel()
	const one, other = "f0123456789abcde0123456789abcde0", "0f123456789abcde0123456789abcde0"
	read := func(token, in string) string {
		rec := &recorder{}
		r := NewProofReader(rec)
		_, _ = r.Write([]byte(ProofAnnounce + token + "\n" + in))
		r.Flush()
		return rec.String()
	}
	for _, guess := range []string{
		// A frame's start, then a first digit: gone under the token it starts, shown under the other.
		"a\x1ef\n",
		"a\x1e0\n",
		// The same after a frame's end.
		"a\x1ff\n",
		// A longer start of one of the tokens, as a second round's guesses are.
		"a\x1ef0123\n",
		"a\x1ff0123456789abcde\n",
	} {
		if a, b := read(one, guess), read(other, guess); a != b {
			t.Errorf("the guess %q shows as %q under one token and %q under another: it tells the token's digits", guess, a, b)
		}
	}
}
