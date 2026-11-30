package cli

import "testing"

// Review round 1 (opus1): WordsError names nothing when a word that looks like a flag stands
// where a name ending in ... is (remove <id>... given remove -x): it returns at the ... before
// the flag check, so its message is "--step remove needs " with no word and nothing needed.
// Latent: today's callers reach it only with words missing.
func TestReviewOpus1WordsErrorFlagAtVariadic(t *testing.T) {
	t.Parallel()
	u := WordsError("--step", []string{"remove", "-x"}, "remove", "<id>...")
	if got := u.Err().Error(); got != "--step remove takes no -x" {
		t.Errorf("got %q", got)
	}
}
