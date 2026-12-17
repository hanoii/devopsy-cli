package remote

import (
	"crypto/sha256"
	"encoding/base64"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Bug (review 4): the last key's guard hands awk the ways in the operator read as one argument
// (keysLeft's -v w=), and Linux takes no argument over 128 KiB (MAX_ARG_STRLEN): with more ways
// in than fit (some 180 RSA keys of 4096 bits, 240 of 3072), awk never runs, the guard reads
// that as no way left, and every removal of a way in is refused as the last key's, a leaked
// key's included. The removal went by a grep of the file before, at any size.
func TestKeysRemoveAmongManyWaysIn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	var content strings.Builder
	var first string
	for i := range 200 {
		// An RSA key of 4096 bits as ssh-keygen writes it: e 65537, n with its first bit set.
		var n []byte
		for j := 0; len(n) < 512; j++ {
			sum := sha256.Sum256([]byte(strconv.Itoa(i) + "." + strconv.Itoa(j)))
			n = append(n, sum[:]...)
		}
		n[0] |= 0x80
		blob := base64.StdEncoding.EncodeToString(mpint(mpint(sshString(nil, []byte("ssh-rsa")), []byte{1, 0, 1}), n))
		if k := (AuthorizedKey{Type: "ssh-rsa", Blob: blob}); !k.Standard() || !k.LetsIn() {
			t.Fatalf("key %d is no way in as devopsy reads it", i)
		}
		if i == 0 {
			first = blob
		}
		content.WriteString("ssh-rsa " + blob + " key" + strconv.Itoa(i) + "\n")
	}
	write(t, keys, content.String())
	if code := removeKey(t, home, first); code != 0 || strings.Contains(readFile(keys), first) {
		t.Errorf("one way in of 200 removed: exit %d, the key still there %v; want it gone, 199 ways in being left", code, strings.Contains(readFile(keys), first))
	}
}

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
