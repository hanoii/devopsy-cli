package main

import (
	"strings"
	"testing"
)

// Review round 4 (Opus), a bug: the last key's guard counts as a way in a line whose options
// sshd refuses. WaysIn reads a key's type alone (LetsIn), and sshd skips a line whose options
// it does not parse (auth_check_authkey_line, sshauthopt_parse: an option it does not know, a
// value with no quotes), so such a line lets no one in. With the admin's key and a CI key whose
// option was mistyped (restricted for restrict), removing the admin's key goes through, the
// server's guard counting the same blob, and nobody logs in again. Tried for this review with
// OpenSSH 10.0p2's sshd: a key's line with restricted, or foo, before it lets no one in, the
// same line without it lets its key in. The add says "authorized" for such a line too.
func TestReview4OpusGuardCountsALineSSHDRefuses(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	ci, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nrestricted ssh-ed25519 "+ci+" ci\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 || !strings.Contains(readString(authorized), keep) {
		t.Errorf("the one key sshd lets anyone in by removed (%d):\n%s\n%q", code, out, readString(authorized))
	}
}
