package remote

import (
	"strings"
	"testing"
)

// Bug (review 4): UPGRADE-NEXT.md's third step tells an admin that "a key added with
// --restricted is not restricted if its options hold \", or no restrict". v0.92.0's add of a
// public key file naming its key rsa-sha2-256, a name that reader did not know, with a second
// key's words after it, wrote the line below with --restricted (tried with v0.92.0's devopsy
// and OpenSSH 10.0p2's sshd, which gave the key a pty): sshd reads the file's own options
// alone, the restrict added last falling in the comment. Those options hold restrict, inside
// from='s value, and no \", so the step's test passes the key as a restricted one, and no other
// step names it: its fingerprint is the expected key's, and its line is no odd one. A key the
// old add restricted has restrict as the last of its options.
func TestUpgradeStepTellsAnUnrestrictedKey(t *testing.T) {
	t.Parallel()
	line := `from="*,!restrict" rsa-sha2-256 ` + testRSA + ` x,restrict ssh-x QUJD ci`
	k, err := ParseAuthorizedKey(line)
	if err != nil || k == nil || !k.Standard() || !k.LetsIn() {
		t.Fatalf("the line is no key the listing shows: %+v, %v", k, err)
	}
	if k.Restricted() {
		t.Fatalf("the line reads restricted, options %q", k.Options)
	}
	// The step's test, as UPGRADE-NEXT.md words it.
	if told := strings.Contains(k.Options, `\"`) || !strings.Contains(k.Options, "restrict"); !told {
		t.Errorf("options %s: sshd restricts nothing by them, and the step's test, a \\\" in them or no restrict, takes the key for a restricted one", k.Options)
	}
}
