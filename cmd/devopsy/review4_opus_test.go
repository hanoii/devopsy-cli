package main

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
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

// Review round 4 (Opus), a bug: --ssh-keys remove <id> says it removed one line when it removed
// several. The server removes every line of the id (KeysRemoveLineScript), each copy of an odd
// line, and the operator keeps the first odd line of the id only (len(lines) == 0), so its
// line says "removed line 2" while line 4, which the listing warned about apart, went too.
func TestReview4OpusRemoveLineSaysEachLine(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	const odd = "see ssh-ed25519 junk"
	write(t, authorized, "ssh-ed25519 "+keep+" admin\n"+odd+"\n# note\n"+odd+"\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", remote.LineID(odd))
	if code != 0 || strings.Contains(readString(authorized), odd) {
		t.Fatalf("remove by id (%d):\n%s\n%q", code, out, readString(authorized))
	}
	// What it says it removed, before the file it names: lines 2 and 4.
	_, said, _ := strings.Cut(out, "devopsy: removed ")
	said, _, _ = strings.Cut(said, " of ")
	if !strings.Contains(said, "2") || !strings.Contains(said, "4") {
		t.Errorf("two lines removed, %q said:\n%s", said, out)
	}
}
