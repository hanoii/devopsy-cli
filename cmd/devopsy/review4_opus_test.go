package main

import (
	"strings"
	"testing"
)

// Review round 4 (Opus), a bug: --ssh-keys remove <word> refuses a key's removal when the word
// also names an odd line's key that is another key (by a comment both lines have, or a
// fingerprint's start both share), and names that other key: the odd lines holding a key
// (holding) are gathered by the word alone, never checked to hold the key the word matched. The
// refusal's fix removes the odd line, then "the key" by the odd line's key's fingerprint, which
// no line holds once that line went: the second command fails, and the key the word matched,
// laptop's ed25519, is named by neither. The word names two keys here, as two keys with one
// comment do ("matches several keys").
func TestReview4OpusHeldElsewhereNamesAnotherKey(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	mine, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+mine+" laptop\nssh-rsa "+rsaVariant(t, "rsa-sha2-512", 0)+" laptop\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", "laptop")
	if code != 1 || !strings.Contains(readString(authorized), mine) {
		t.Fatalf("a word naming two keys removed one (%d):\n%s\n%s", code, out, readString(authorized))
	}
	// Each command the refusal offers, run in turn, works.
	for _, line := range strings.Split(out, "\n") {
		_, cmd, ok := strings.Cut(line, "$ devopsy @prod ")
		if !ok {
			continue
		}
		if o, c := run("", append([]string{"@prod"}, strings.Fields(cmd)...)...); c != 0 {
			t.Errorf("the refusal's fix %q failed (%d):\n%s\nthe refusal:\n%s", cmd, c, o, out)
		}
	}
}
