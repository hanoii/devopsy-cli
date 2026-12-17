package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review 2's keys: a key's blob, an ed25519 one and an RSA one, both public.
const (
	review2Ed  = "AAAAC3NzaC1lZDI1NTE5AAAAIGuIWmBZ6ptTIoH7HAsJijhnlvnj3QpScG89FG4d3h//"
	review2Ed2 = "AAAAC3NzaC1lZDI1NTE5AAAAIMS2J6mr/mrAGoZkhQXr8ywg2ne4hHaQbRvL0Ac3H30z"
	review2RSA = "AAAAB3NzaC1yc2EAAAADAQABAAABAQCs89Jm6IOz6JoCxd/VvZYzLwUBoTJZeBxb8c5pR2FbSw8FYs0+rBYFovX62PopK7Vud+bW9Q93tqxM5nWaF/t4fVQzRcEhhWy7WWQtb0jnvEhLrnAx7Wx8OwmEVboCQSzF4tHV2P67jEi6DdFYpNJBhh7dknpKOBMueZo/g2WQYy75DettK1YRlZW7wOeoJzQttxZLO9wm1pRvhsNvZVwsiSPF0shETGCyTO+fd4ZYRLO4lTScfhyBaSq6UFHQv6wdJk6T5XT8xnoZlM0VVKv9yM6PpN1sSGXHjkucKJbYq/VaxvJaZDSKRhvLfH4UWE+LdzIFOOSm37T/vBkOlIZV"
)

// review2Remove runs KeysRemoveScript for the deploy user's keys in home, stdin the blob, as
// the operator's devopsy sends it: its exit.
func review2Remove(t *testing.T, home, blob string) int {
	t.Helper()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveScript("", ""))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(blob + "\n")
	out, _ := cmd.CombinedOutput()
	if c := cmd.ProcessState.ExitCode(); c != 0 {
		t.Logf("exit %d:\n%s", c, out)
	}
	return cmd.ProcessState.ExitCode()
}

// Bug (review 2): sshd reads rsa-sha2-256 and rsa-sha2-512 as an RSA key's type
// (sshkey_type_from_name matches the signature-only names too; sshd 10.0p2 logs in by such a
// line, options or none, and ssh-keygen -lf reads it), where ParseAuthorizedKey and keyBlobAwk
// take a type by its ssh-, ecdsa- or sk- prefix alone. Such a line in the deploy user's
// authorized_keys is a way in that --ssh-keys never lists, --ssh-keys remove never finds, and
// the last key's guard never counts.
func TestReview2SSHDKeyTypeNamesAreKeys(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"rsa-sha2-512", "restrict rsa-sha2-256"} {
		if k, err := ParseAuthorizedKey(head + " " + review2RSA + " ci"); err != nil || k == nil || k.Blob != review2RSA {
			t.Errorf("%s <blob> ci: sshd lets its key in, the listing reads none (%v)", head, err != nil)
		}
	}
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	write(t, keys, "ssh-ed25519 "+review2Ed+" laptop\nrsa-sha2-512 "+review2RSA+" ci\n")
	if code := review2Remove(t, home, review2RSA); code != 0 || strings.Contains(readFile(keys), review2RSA) {
		t.Errorf("a removal of a key sshd lets in: exit %d, the key still there", code)
	}
}

// Bug (review 2): a key's line ending in \r with no comment after its blob (a file saved with
// CRLF) is a key sshd lets in (its base64 decoder skips the \r; sshd 10.0p2 logs in by it) and
// the listing shows (ParseAuthorizedKey trims it), yet keyblob reads its blob with the \r, so
// --ssh-keys remove of the key it listed says "that key is not authorized" and leaves it. Before
// keyBlobAwk the removal's grep -F found it.
func TestReview2KeysRemoveACRLFLine(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	write(t, keys, "ssh-ed25519 "+review2Ed+" laptop\r\nssh-ed25519 "+review2Ed2+"\r\n")
	listed := ParseAuthorizedKeys(readFile(keys))
	if len(listed) != 2 || listed[1].Blob != review2Ed2 {
		t.Fatalf("the listing: %+v", listed)
	}
	if code := review2Remove(t, home, listed[1].Blob); code != 0 || strings.Contains(readFile(keys), review2Ed2) {
		t.Errorf("a removal of a listed key: exit %d, file %q", code, readFile(keys))
	}
}

// Bug (review 2): the deploy user's last key's guard in the removal's script (keysLeft) reads a
// key's words anywhere in a line, inside a quoted option's value too, where sshd, KeysLeft and
// the operator's own count read the line as no key: with two removals at once, the second
// passes the guard and leaves the deploy user no key sshd takes. It is the one reader of a key's
// line not walking quotes as sshd does (splitQuoted, keyBlobAwk).
func TestReview2KeysLeftReadsQuotesAsSSHD(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "keys")
	write(t, f, `command="check ssh-ed25519 `+review2Ed2+` --strict" junk`+"\n")
	shell := exec.Command("sh", "-c", keysLeft(`"$1"`), "sh", f).Run() == nil
	if got := KeysLeft(f); got || shell {
		t.Errorf("a line quoting a key's words: KeysLeft %v, the script's %v, want both false", got, shell)
	}
}
