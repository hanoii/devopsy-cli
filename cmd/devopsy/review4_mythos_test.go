package main

import (
	"strings"
	"testing"
)

// Bug (review 4): the last key's guard counts as a way in a key whose expiry-time passed, which
// sshd lets no one in by ("entry expired", tried with OpenSSH 10.0p2's sshd: the admin's key
// removed beside a key expired since 2026-01-01, no login was left). WaysIn reads a key's type
// alone (LetsIn), on the operator's side and in the ways it sends the server's guard, so a
// temporary key left in the file after its date voids the guard: the one key sshd lets anyone in
// by goes. Its options are ones sshd parses, unlike a mistyped option's.
func TestLastKeyBesideAnExpiredOne(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	gone, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nexpiry-time=\"20200101\" ssh-ed25519 "+gone+" contractor\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 || !strings.Contains(readString(authorized), keep) {
		t.Errorf("the one key sshd lets anyone in by removed beside an expired one (%d):\n%s\n%q", code, out, readString(authorized))
	}
}
