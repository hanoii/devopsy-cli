package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (Mythos), a bug: a NUL in a public key file unrestricts the key that
// --ssh-keys add --restricted writes. The operator's devopsy reads the file's bytes, a NUL
// among them, so in
//
//	environment="X=a\<NUL>" ssh-ed25519 <key> c" ssh-ed25519 <key> ci@runner
//
// it reads \ and " apart: the value ends at that quote, the options are that one field, and
// restrict goes after it. The server's script takes the line with the shell's read, which
// drops a NUL (dash, bash and busybox ash alike, no other byte), so the line it writes holds
// \" where the NUL was. sshd skips \" whole: the value runs on over ",restrict" and the key's
// words to the quote in what the operator read as the comment, and the key after that quote is
// let in with restrict a part of X's value. The script's own check passes, since it reads the
// same blob after the options, and devopsy says the key is restricted. Tried with the real
// script and OpenSSH 10.0p2 for this review: the login got a pty and a forwarded port. Round
// 1's bug by another byte: the line the operator read is not the line the server wrote.
//
// It fails where sh's read drops a NUL, as dash does on a server and in the Linux checks.
func TestReview3MythosANULUnrestrictsAKey(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	admin, _ := ed25519Key(1)
	key, _ := ed25519Key(2)
	const head = "ssh-ed25519 "
	write(t, authorized, head+admin+" admin\n", 0o600)
	pub := filepath.Join(tmp, "ci.pub")
	write(t, pub, `environment="X=a\`+"\x00"+`" ssh-ed25519 `+key+` c" ssh-ed25519 `+key+" ci@runner\n", 0o644)
	out, code := run("", "@prod", "--ssh-keys", "add", pub, "--restricted")
	lines := strings.Split(strings.TrimSpace(readString(authorized)), "\n")
	if code != 0 {
		// Refused: nothing of the file is authorized.
		if len(lines) != 1 {
			t.Errorf("an add that failed (%d) wrote:\n%s\n%s", code, out, readString(authorized))
		}
		return
	}
	// Added: the line as sshd reads it, which holds no NUL, is the key restricted.
	last := lines[len(lines)-1]
	if k, err := remote.ParseAuthorizedKey(last); err != nil || k == nil || k.Blob != key || !k.Restricted() {
		t.Errorf("add --restricted wrote a line sshd reads unrestricted:\n%q\nand said:\n%s", last, out)
	}
}
