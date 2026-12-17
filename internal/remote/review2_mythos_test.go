package remote

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 2 of feat/activity-access, the Mythos reviewer's: each test here fails, and
// proves the bug its comment names.

// Bug: sshd skips white space inside a key's blob (its base64 decoder, b64_pton, skips whatever
// isspace says: a vertical tab, a form feed, a CR), so a line whose blob holds one lets its key
// in (sshd 10.0 logs in by it, tried, and ssh-keygen -lf reads it). The one reader of a key's
// line reads it as no key: Go's base64 skips only CR and LF, and keyblob gives the blob with the
// byte in it. Such a line in the deploy user's authorized_keys is a way in --ssh-keys neither
// lists nor removes, as a line whose type is rsa-sha2-512 is, and the fix's upgrade step, which
// finds the keys the old reader added wrongly by listing them, misses one whose real key is
// written so, the old add never having read that part of the line.
func TestReview2MythosBlobReadAsSSHDDecodesIt(t *testing.T) {
	t.Parallel()
	const ed = "AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK"
	want, _ := AuthorizedKey{Blob: ed}.Fingerprint()
	keygen, _ := exec.LookPath("ssh-keygen")
	for name, line := range map[string]string{
		"a vertical tab": "ssh-ed25519 " + ed[:20] + "\v" + ed[20:] + " ci@runner",
		"a form feed":    "restrict ssh-ed25519 " + ed[:40] + "\f" + ed[40:] + " ci@runner",
	} {
		// The test's premise, by OpenSSH's own reader where there is one.
		if keygen != "" {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			if out, err := exec.Command(keygen, "-lf", f).CombinedOutput(); err != nil || !strings.Contains(string(out), want+" ") {
				t.Fatalf("%s: ssh-keygen does not read %s in %q (%v): %s", name, want, line, err, out)
			}
		}
		got := "no key"
		if k, err := ParseAuthorizedKey(line); err == nil && k != nil {
			got, _ = k.Fingerprint()
		}
		if got != want {
			t.Errorf("%s in the blob: ParseAuthorizedKey reads %s, sshd lets in %s", name, got, want)
		}
		// The scripts find a key's lines by the blob the operator read: the same one, as
		// sshd decodes it.
		cmd := exec.Command("awk", keyBlobAwk+"{ print keyblob($0) }")
		cmd.Stdin = strings.NewReader(line + "\n")
		out, err := cmd.Output()
		if fp, _ := (AuthorizedKey{Blob: strings.TrimSuffix(string(out), "\n")}).Fingerprint(); err != nil || fp != want {
			t.Errorf("%s in the blob: keyblob reads %q (%v), no blob of %s as the operator's reader takes one", name, out, err, want)
		}
	}
}
